package spectrace_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/speclint"
	"github.com/tehomio/lotan/internal/spectrace"
)

type pythonReport struct {
	Schema              string              `json:"schema"`
	Enabled             bool                `json:"enabled"`
	Skipped             bool                `json:"skipped"`
	CoverageMode        string              `json:"coverage_mode"`
	RequireEverySpec    bool                `json:"require_every_spec"`
	DiffBase            string              `json:"diff_base"`
	SpecsTotal          int                 `json:"specs_total"`
	SpecsCovered        int                 `json:"specs_covered"`
	SpecsWaived         int                 `json:"specs_waived"`
	RequirementsTotal   int                 `json:"requirements_total"`
	RequirementsCovered int                 `json:"requirements_covered"`
	RequirementsWaived  int                 `json:"requirements_waived"`
	Findings            []spectrace.Finding `json:"findings"`
	LintFindings        []spectrace.Finding `json:"lint_findings"`
	ExitCode            int                 `json:"exit_code"`
}

func requirePython311(t *testing.T) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found on PATH")
	}
	out, err := exec.Command(py, "-c", "import sys; print(f'{sys.version_info.major}.{sys.version_info.minor}')").Output()
	if err != nil {
		t.Skipf("python3 version check failed: %v", err)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ".")
	if len(parts) < 2 {
		t.Skipf("unexpected python3 version output: %q", string(out))
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || major < 3 || (major == 3 && minor < 11) {
		t.Skipf("python3 >= 3.11 required, found %s", strings.TrimSpace(string(out)))
	}
	return py
}

func specCheckScriptPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	script := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".lotan", "scripts", "spec_check.py"))
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("spec_check.py not found at %s: %v", script, err)
	}
	return script
}

func runPythonChecker(t *testing.T, py, script, dir string, args ...string) (pythonReport, int, string) {
	t.Helper()
	cmd := exec.Command(py, append([]string{script}, args...)...)
	cmd.Dir = dir
	// Scrub git vars just in case the test runs inside a git hook.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name != "GIT_DIR" && name != "GIT_WORK_TREE" && name != "GIT_INDEX_FILE" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("exec python3 spec_check.py: %v", err)
		}
	}
	var rep pythonReport
	if stdout.Len() > 0 && exitCode != spectrace.ExitError {
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal python JSON (exit=%d, stderr=%q): %v\nstdout:\n%s", exitCode, stderr.String(), err, stdout.String())
		}
	}
	return rep, exitCode, stderr.String()
}

func parityGitInit(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	writeRepo(t, dir, files)
	g := spectrace.RepoGit(dir)
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
		{"config", "commit.gpgsign", "false"},
		{"add", "-A"},
		{"commit", "-m", "base"},
	} {
		if _, err := g(args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
}

func parityGitCommit(t *testing.T, dir string, edits map[string]string, msg string) {
	t.Helper()
	for rel, body := range edits {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if body == "" {
			if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g := spectrace.RepoGit(dir)
	for _, args := range [][]string{
		{"add", "-A"},
		{"commit", "-m", msg},
	} {
		if _, err := g(args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
}

// parityBaseRepo uses comment annotations across Python, TypeScript, Rust, SQL,
// HTML, and Go so both Go spectrace and standalone Python spec_check.py see the
// exact same bindings.
func parityBaseRepo() map[string]string {
	return map[string]string{
		authSpec:    authSrc,
		billingSpec: billingSrc,
		nestedSpec:  nestedSrc,
		pyTest:      "import pytest\n\n# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation\ndef test_rotation():\n    assert \"# @spec-ref: openspec/specs/app/auth/spec.md#Ghost\"\n",
		tsTest: "// @spec-waiver: openspec/specs/app/auth/spec.md#External IdP | external-repo: verified in IdP repo\n" +
			"/*\n * @spec-ref: openspec/specs/app/auth/spec.md#Password reset\n */\ntest('reset', () => {});\n",
		rsTest:   "#[test]\n/// @spec-ref: openspec/specs/app/auth/spec.md#Session   expiry\nfn expires() {}\n",
		sqlTest:  "-- @spec-ref: openspec/specs/app/billing/spec.md#Invoice totals\nSELECT 1;\n",
		goTest:   "package itest_test\n\n// @spec-ref: openspec/specs/app/auth/spec.md#Login audit\nfunc TestLoginAudit() {}\n",
		htmlTest: "<!-- @spec-ref: openspec/specs/app/auth/spec.md#Login banner -->\n<!-- @spec-ref: openspec/specs/app/a/b/c/spec.md#Deep nested -->\n<p>banner</p>\n",
	}
}

func findingKeys(fs []spectrace.Finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Severity+"|"+f.Rule+"|"+f.File+"|"+strconv.Itoa(f.Line)+"|"+f.SpecRef)
	}
	return out
}

func assertGoPythonParity(t *testing.T, py, script, dir string, o spectrace.Options) (spectrace.Report, pythonReport) {
	t.Helper()
	goOpts := o
	goOpts.FS = os.DirFS(dir)
	goOpts.Git = spectrace.RepoGit(dir)
	if goOpts.TestGlobs == nil {
		goOpts.TestGlobs = testGlobs
	}
	goRep, err := spectrace.Check(goOpts)
	if err != nil {
		t.Fatalf("spectrace.Check error: %v", err)
	}

	args := []string{"--no-lint", "--json"}
	if goOpts.SpecGlob != "" {
		args = append(args, "--spec-glob", goOpts.SpecGlob)
	}
	for _, g := range goOpts.TestGlobs {
		args = append(args, "--test-glob", g)
	}
	if goOpts.WaiverFile != "" {
		args = append(args, "--waiver-file", goOpts.WaiverFile)
	}
	if goOpts.DiffBase != "" {
		args = append(args, "--diff-base", goOpts.DiffBase)
	}
	if goOpts.CoverageMode != "" {
		args = append(args, "--coverage-mode", goOpts.CoverageMode)
	}
	if goOpts.RequireEverySpec {
		args = append(args, "--require-every-spec")
	}

	pyRep, pyExit, stderr := runPythonChecker(t, py, script, dir, args...)
	if pyExit != goRep.ExitCode {
		t.Fatalf("exit code mismatch: python=%d (stderr=%q) go=%d\npython findings: %+v\ngo findings: %+v",
			pyExit, stderr, goRep.ExitCode, pyRep.Findings, goRep.Findings)
	}
	if pyRep.Schema != spectrace.Schema || pyRep.ExitCode != goRep.ExitCode {
		t.Fatalf("header mismatch: python=(schema=%q exit=%d) go=(schema=%q exit=%d)",
			pyRep.Schema, pyRep.ExitCode, goRep.Schema, goRep.ExitCode)
	}
	if pyRep.SpecsTotal != goRep.SpecsTotal || pyRep.SpecsCovered != goRep.SpecsCovered || pyRep.SpecsWaived != goRep.SpecsWaived ||
		pyRep.RequirementsTotal != goRep.RequirementsTotal || pyRep.RequirementsCovered != goRep.RequirementsCovered || pyRep.RequirementsWaived != goRep.RequirementsWaived {
		t.Fatalf("counter mismatch:\npython: specs=%d/%d/%d reqs=%d/%d/%d\ngo:     specs=%d/%d/%d reqs=%d/%d/%d",
			pyRep.SpecsTotal, pyRep.SpecsCovered, pyRep.SpecsWaived, pyRep.RequirementsTotal, pyRep.RequirementsCovered, pyRep.RequirementsWaived,
			goRep.SpecsTotal, goRep.SpecsCovered, goRep.SpecsWaived, goRep.RequirementsTotal, goRep.RequirementsCovered, goRep.RequirementsWaived)
	}
	gotPy := findingKeys(pyRep.Findings)
	gotGo := findingKeys(goRep.Findings)
	if !slices.Equal(gotPy, gotGo) {
		t.Fatalf("findings mismatch:\npython:\n  %s\ngo:\n  %s",
			strings.Join(gotPy, "\n  "), strings.Join(gotGo, "\n  "))
	}
	return goRep, pyRep
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Zero-dependency Python standalone checker parity
func TestPythonParityTraceabilityFixtures(t *testing.T) {
	py := requirePython311(t)
	script := specCheckScriptPath(t)

	t.Run("clean with 4-level nested spec", func(t *testing.T) {
		dir := t.TempDir()
		parityGitInit(t, dir, parityBaseRepo())
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if goRep.ExitCode != spectrace.ExitClean || goRep.SpecsTotal != 3 || goRep.RequirementsTotal != 8 {
			t.Fatalf("unexpected clean report: %+v", goRep)
		}
	})

	t.Run("dangling-ref", func(t *testing.T) {
		dir := t.TempDir()
		parityGitInit(t, dir, with(parityBaseRepo(), map[string]string{
			pyTest: "# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation\n# @spec-ref: openspec/specs/app/auth/spec.md#Missing req\n",
		}))
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			CoverageMode: spectrace.CoverageAll,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 1 || goRep.Findings[0].Rule != spectrace.RuleDanglingRef {
			t.Fatalf("expected 1 dangling-ref finding, got %+v", goRep.Findings)
		}
	})

	t.Run("diff mode invalid UTF-8 in changed spec", func(t *testing.T) {
		dir := t.TempDir()
		parityGitInit(t, dir, parityBaseRepo())

		badAuth := strings.Replace(authSrc, "Tokens rotate.", "Tokens rotate \xff\xfe.", 1)
		parityGitCommit(t, dir, map[string]string{
			authSpec: badAuth,
		}, "add invalid utf-8 to auth spec")

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			DiffBase:     "HEAD~1",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 1 || goRep.Findings[0].Rule != spectrace.RuleSpecDrift {
			t.Fatalf("expected 1 spec-drift finding, got %+v", goRep.Findings)
		}
	})

	t.Run("uncovered-requirement", func(t *testing.T) {
		dir := t.TempDir()
		parityGitInit(t, dir, with(parityBaseRepo(), map[string]string{
			sqlTest: "SELECT 1;\n",
		}))
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if goRep.ExitCode != spectrace.ExitFindings {
			t.Fatalf("expected findings, got clean")
		}
		rules := make([]string, 0, len(goRep.Findings))
		for _, f := range goRep.Findings {
			rules = append(rules, f.Rule)
		}
		if !slices.Contains(rules, spectrace.RuleUncoveredRequirement) || !slices.Contains(rules, spectrace.RuleUncoveredSpecFile) {
			t.Fatalf("expected uncovered-requirement and uncovered-spec-file, got %v", rules)
		}
	})

	t.Run("duplicate-requirement", func(t *testing.T) {
		dir := t.TempDir()
		dupBilling := "# billing Specification\n\n## Requirements\n\n### Requirement: Invoice totals\nTotals add up.\n\n### Requirement:   Invoice  totals\nDuplicate.\n"
		parityGitInit(t, dir, with(parityBaseRepo(), map[string]string{
			billingSpec: dupBilling,
		}))
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			CoverageMode: spectrace.CoverageAll,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 1 || goRep.Findings[0].Rule != spectrace.RuleDuplicateRequirement {
			t.Fatalf("expected 1 duplicate-requirement finding, got %+v", goRep.Findings)
		}
	})

	t.Run("spec-drift MODIFIED and REMOVED", func(t *testing.T) {
		dir := t.TempDir()
		parityGitInit(t, dir, parityBaseRepo())

		// Branch modifies Token rotation (pyTest untouched) and removes Invoice totals (sqlTest still binds it).
		modAuth := strings.Replace(authSrc, "Tokens rotate.", "Tokens rotate every hour.", 1)
		remBilling := "# billing Specification\n\n## Requirements\n"
		parityGitCommit(t, dir, map[string]string{
			authSpec:    modAuth,
			billingSpec: remBilling,
		}, "modify auth and remove billing req")

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			DiffBase:     "HEAD~1",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 2 {
			t.Fatalf("expected 2 spec-drift findings, got %+v", goRep.Findings)
		}
		for _, f := range goRep.Findings {
			if f.Rule != spectrace.RuleSpecDrift {
				t.Fatalf("expected spec-drift, got %+v", f)
			}
		}

		// Acknowledging MODIFIED with @spec-drift-reviewed clears that drift while REMOVED stays.
		parityGitCommit(t, dir, map[string]string{
			pyTest: "# @spec-drift-reviewed: change-1\n# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation\n",
		}, "acknowledge auth drift")

		goRep2, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			DiffBase:     "HEAD~2",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep2.ExitCode != spectrace.ExitFindings || len(goRep2.Findings) != 1 || goRep2.Findings[0].Rule != spectrace.RuleSpecDrift {
			t.Fatalf("expected 1 remaining spec-drift finding for REMOVED, got %+v", goRep2.Findings)
		}
	})

	t.Run("waiver file and inline waiver", func(t *testing.T) {
		dir := t.TempDir()
		waiverTOML := "[[waiver]]\nspec_ref = \"" + billingSpec + "#Invoice totals\"\nreason = \"external-repo: tested in billing service\"\n"
		parityGitInit(t, dir, with(parityBaseRepo(), map[string]string{
			sqlTest: "SELECT 1;\n",
			waivers: waiverTOML,
		}))
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			WaiverFile:       waivers,
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if goRep.ExitCode != spectrace.ExitClean || goRep.RequirementsWaived != 2 || goRep.SpecsWaived != 1 {
			t.Fatalf("expected clean with 2 waived reqs (1 inline + 1 TOML) and 1 waived spec, got %+v", goRep)
		}
	})

	t.Run("unarchived planning delta indexed for resolution only", func(t *testing.T) {
		dir := t.TempDir()
		deltaSrc := "# auth delta\n\n## ADDED Requirements\n\n### Requirement: Passkey login\nPasskeys SHALL work.\n"
		parityGitInit(t, dir, with(parityBaseRepo(), map[string]string{
			delta: deltaSrc,
			pyTest: "# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation\n" +
				"# @spec-ref: openspec/specs/app/auth/spec.md#Passkey login\n",
		}))
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if goRep.ExitCode != spectrace.ExitClean || goRep.RequirementsTotal != 8 {
			t.Fatalf("planning delta should resolve without increasing canonical RequirementsTotal=8, got %+v", goRep)
		}
	})

	t.Run("non-LF line separators in spec with diff-base drift", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/sep/spec.md"
		testPath := "tests/test_sep.py"
		purposeSep := strings.Repeat("\u2028", 9) + "\u2029\u0085\x0b\x0c\x1c\x1d\x1e"
		baseSpec := "# Sep Specification\r\n\r\n" +
			"## Purpose\n" +
			"Contains non-LF separators: " + purposeSep + " end.\n" +
			"Inline form feed before heading\x0c### Requirement: Ghost\n\n" +
			"## Requirements\n\n" +
			"###\x0bRequirement: GhostVT\n\n" +
			"### Requirement: Alpha works\n" +
			"Alpha SHALL work.\n" +
			"\x1c\n\n" +
			"### Requirement: Beta works\n" +
			"Beta SHALL work.\n"
		parityGitInit(t, dir, map[string]string{
			specPath: baseSpec,
			testPath: "# @spec-ref: " + specPath + "#Alpha works\n",
		})

		// Changing uncovered Beta's SHALL text must trigger uncovered-requirement in diff mode.
		modBeta := strings.Replace(baseSpec, "Beta SHALL work.", "Beta SHALL work reliably.", 1)
		parityGitCommit(t, dir, map[string]string{
			specPath: modBeta,
		}, "modify beta requirement")

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"tests/**/test_*.py"},
			DiffBase:     "HEAD~1",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep.ExitCode != spectrace.ExitFindings || goRep.RequirementsTotal != 2 || len(goRep.Findings) != 1 || goRep.Findings[0].Rule != spectrace.RuleUncoveredRequirement {
			t.Fatalf("expected 1 uncovered-requirement finding and 2 total requirements, got %+v", goRep)
		}

		// Changing a \x1c-only line at the end of covered Alpha's body without touching testPath must trigger spec-drift.
		modAlphaSep := strings.Replace(modBeta, "\n\x1c\n", "\n\x1c\x1d\n", 1)
		parityGitCommit(t, dir, map[string]string{
			specPath: modAlphaSep,
		}, "modify x1c-only line in alpha body")

		goRep2, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"tests/**/test_*.py"},
			DiffBase:     "HEAD~1",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep2.ExitCode != spectrace.ExitFindings || len(goRep2.Findings) != 1 || goRep2.Findings[0].Rule != spectrace.RuleSpecDrift {
			t.Fatalf("expected 1 spec-drift finding for x1c-only body line change, got %+v", goRep2)
		}
	})

	t.Run("Go-space title normalization and RE2 marker whitespace", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/ws/spec.md"
		testPath := "tests/test_ws.py"
		specSrc := "# WS Specification\n\n## Requirements\n\n" +
			"### Requirement: Alpha\x1cworks\nAlpha SHALL work.\n\n" +
			"### Requirement: Beta works\nBeta SHALL work.\n"
		testSrc := "# @spec-ref: " + specPath + "#Alpha works\n" +
			"\x0b# @spec-ref: " + specPath + "#Beta works\n"
		parityGitInit(t, dir, map[string]string{
			specPath: specSrc,
			testPath: testSrc,
		})

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"tests/**/test_*.py"},
			CoverageMode: spectrace.CoverageAll,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 3 {
			t.Fatalf("expected 3 findings (dangling Alpha works + uncovered Alpha\\x1cworks + uncovered Beta works), got %+v", goRep.Findings)
		}
	})

	t.Run("non-LF line separators in test file preserve line numbers", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/sep/spec.md"
		testPath := "tests/test_sep.py"
		specSrc := "# Sep Specification\n\n## Requirements\n\n" +
			"### Requirement: Alpha works\nAlpha SHALL work.\n\n" +
			"### Requirement: Beta works\nBeta SHALL work.\n"
		testSrc := "payload = \"\u2028\u2029\u0085\x0b\x0c\x1c\x1d\x1e\"\r\n" +
			"tricky = \"x\x0c# @spec-ref: " + specPath + "#Beta works\"\n" +
			"# @spec-ref: " + specPath + "#Alpha works\n" +
			"# @spec-ref: " + specPath + "#Missing req\n"
		parityGitInit(t, dir, map[string]string{
			specPath: specSrc,
			testPath: testSrc,
		})

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"tests/**/test_*.py"},
			CoverageMode: spectrace.CoverageAll,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 2 {
			t.Fatalf("expected 2 findings (uncovered Beta + dangling Missing req), got %+v", goRep.Findings)
		}
		var sawDanglingLine4, sawUncoveredBeta bool
		for _, f := range goRep.Findings {
			if f.Rule == spectrace.RuleDanglingRef && f.File == testPath && f.Line == 4 {
				sawDanglingLine4 = true
			}
			if f.Rule == spectrace.RuleUncoveredRequirement && f.SpecRef == specPath+"#Beta works" {
				sawUncoveredBeta = true
			}
		}
		if !sawDanglingLine4 || !sawUncoveredBeta {
			t.Fatalf("expected dangling-ref on line 4 and uncovered Beta, got %+v", goRep.Findings)
		}
	})

	t.Run("Go trailing comments and skipped string/raw-string/rune literals (C1, C3)", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/go/spec.md"
		testPath := "internal/go_syntax_test.go"
		specSrc := "# Go Syntax Specification\n\n## Requirements\n\n" +
			"### Requirement: Alpha\nAlpha SHALL work.\n\n" +
			"### Requirement: Beta\nBeta SHALL work.\n\n" +
			"### Requirement: Gamma\nGamma SHALL work.\n\n" +
			"### Requirement: Delta\nDelta SHALL work.\n\n" +
			"### Requirement: Epsilon\nEpsilon SHALL work.\n"
		testSrc := "package go_test\n\n" +
			"func TestGoSyntax() {\n" +
			"\tx := 1 // @spec-ref: " + specPath + "#Alpha\n" +
			"\ty := 2 /* @spec-ref: " + specPath + "#Beta */\n" +
			"\tz := 3 /* note */ // @spec-ref: " + specPath + "#Gamma\n" +
			"\tw := 4 /*\n" +
			"\t@spec-ref: " + specPath + "#Delta\n" +
			"\t*/\n" +
			"\t_ = \"escaped \\\" // @spec-ref: " + specPath + "#GhostInterp\"\n" +
			"\t_ = `raw string\n" +
			"// @spec-ref: " + specPath + "#GhostRawLine\n" +
			"/* @spec-ref: " + specPath + "#GhostRawBlock */\n" +
			"`\n" +
			"\t_ = '\"' // @spec-ref: " + specPath + "#Epsilon\n" +
			"\t_ = '`'\n" +
			"\t_, _, _, _ = x, y, z, w\n" +
			"}\n"
		parityGitInit(t, dir, map[string]string{
			specPath: specSrc,
			testPath: testSrc,
		})

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:        []string{"internal/**/*_test.go"},
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if goRep.ExitCode != spectrace.ExitClean || goRep.RequirementsCovered != 5 {
			t.Fatalf("expected clean report with 5 covered requirements, got %+v", goRep)
		}

		// Verify line numbers after multi-line raw string and rune literals match exactly on a dangling ref.
		danglingSrc := strings.Replace(testSrc, "\t_, _, _, _ = x, y, z, w\n",
			"\t_, _, _, _ = x, y, z, w // @spec-ref: "+specPath+"#Missing\n", 1)
		parityGitCommit(t, dir, map[string]string{
			testPath: danglingSrc,
		}, "add trailing dangling ref after raw string and runes")

		goRep2, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"internal/**/*_test.go"},
			CoverageMode: spectrace.CoverageAll,
		})
		if goRep2.ExitCode != spectrace.ExitFindings || len(goRep2.Findings) != 1 ||
			goRep2.Findings[0].Rule != spectrace.RuleDanglingRef || goRep2.Findings[0].Line != 17 {
			t.Fatalf("expected 1 dangling-ref on line 17, got %+v", goRep2.Findings)
		}
	})

	t.Run("Go itaudit:drift-reviewed marker parity (C5)", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/drift/spec.md"
		testPath := "internal/drift_test.go"
		specSrc := "# Drift Specification\n\n## Requirements\n\n" +
			"### Requirement: Alpha\nAlpha SHALL work.\n"
		testSrc := "package drift_test\n\n" +
			"func TestDrift() {\n" +
			"\t_ = `// itaudit:drift-reviewed=fake-in-raw-string`\n" +
			"\tx := 1 // @spec-ref: " + specPath + "#Alpha\n" +
			"\t_ = x\n" +
			"}\n"
		parityGitInit(t, dir, map[string]string{
			specPath: specSrc,
			testPath: testSrc,
		})

		// Modifying Alpha without touching testPath must report spec-drift (fake ack in raw string ignored).
		modSpec := strings.Replace(specSrc, "Alpha SHALL work.", "Alpha SHALL work reliably.", 1)
		parityGitCommit(t, dir, map[string]string{
			specPath: modSpec,
		}, "modify Alpha")

		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"internal/**/*_test.go"},
			DiffBase:     "HEAD~1",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep.ExitCode != spectrace.ExitFindings || len(goRep.Findings) != 1 || goRep.Findings[0].Rule != spectrace.RuleSpecDrift {
			t.Fatalf("expected 1 spec-drift finding, got %+v", goRep.Findings)
		}

		// Commit the ack, then modify Alpha again; the ack suppresses drift.
		ackedTest := strings.Replace(testSrc, "\t_ = x\n", "\t_ = x // itaudit:drift-reviewed=pr-42\n", 1)
		parityGitCommit(t, dir, map[string]string{
			testPath: ackedTest,
		}, "add itaudit drift-reviewed ack")
		modSpec2 := strings.Replace(modSpec, "Alpha SHALL work reliably.", "Alpha SHALL work quickly.", 1)
		parityGitCommit(t, dir, map[string]string{
			specPath: modSpec2,
		}, "modify Alpha again with acked test untouched")

		goRep2, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"internal/**/*_test.go"},
			DiffBase:     "HEAD~1",
			CoverageMode: spectrace.CoverageDiff,
		})
		if goRep2.ExitCode != spectrace.ExitClean || len(goRep2.Findings) != 0 {
			t.Fatalf("expected clean report with itaudit:drift-reviewed=pr-42, got %+v", goRep2.Findings)
		}

		// An empty drift-reviewed marker must report invalid-annotation at the exact line in both Go and Python.
		emptyAckTest := strings.Replace(ackedTest, "itaudit:drift-reviewed=pr-42", "itaudit:drift-reviewed=", 1)
		parityGitCommit(t, dir, map[string]string{
			testPath: emptyAckTest,
		}, "empty itaudit drift-reviewed id")

		goRep3, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			TestGlobs:    []string{"internal/**/*_test.go"},
			CoverageMode: spectrace.CoverageAll,
		})
		if goRep3.ExitCode != spectrace.ExitFindings || len(goRep3.Findings) != 1 ||
			goRep3.Findings[0].Rule != spectrace.RuleInvalidAnnotation || goRep3.Findings[0].Line != 6 {
			t.Fatalf("expected 1 invalid-annotation on line 6, got %+v", goRep3.Findings)
		}
	})
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Zero-dependency Python standalone checker parity
func TestPythonStructuralLintAndConfigDiscovery(t *testing.T) {
	py := requirePython311(t)
	script := specCheckScriptPath(t)

	t.Run("lint catches structural errors and advisory warnings", func(t *testing.T) {
		dir := t.TempDir()
		// Build a clean nested spec and a flawed spec with multiple defects.
		badSpec := "openspec/specs/app/Bad_Name/spec.md"
		parentSpec := "openspec/specs/app/spec.md"
		childSpec := "openspec/specs/app/sub/spec.md"

		// Construct synthetic secret tokens at runtime so static scanners do not flag test fixtures.
		fakeGitHubToken := "ghp_" + strings.Repeat("A", 36)
		fakeVaultToken := "s." + strings.Repeat("B", 24)

		writeRepo(t, dir, map[string]string{
			badSpec: "# Bad Spec\n\n" +
				"## Requirements\n\n" +
				"### Requirement: Duplicate title\n" +
				"This prose lacks a normative keyword and mentions /home/alice/secret.txt and [broken](./does-not-exist.md).\n\n" +
				"### Requirement: Duplicate title\n" +
				"Token " + fakeGitHubToken + " and " + fakeVaultToken + " and benign file.s.txt.\n\n" +
				"#### Scenario: Unbolded step\n" +
				"- WHEN something happens\n" +
				"- THEN it fails\n",
			parentSpec: "# Parent\n\n## Purpose\nParent.\n\n## Requirements\n\n### Requirement: P\nIt SHALL work.\n\n#### Scenario: ok\n- **WHEN** x\n- **THEN** y\n",
			childSpec:  "# Child\n\n## Purpose\nChild.\n\n## Requirements\n\n### Requirement: C\nIt SHALL work.\n\n#### Scenario: ok\n- **WHEN** x\n- **THEN** y\n",
		})

		rep, exitCode, stderr := runPythonChecker(t, py, script, dir, "--lint-only", "--json")
		if exitCode != spectrace.ExitFindings {
			t.Fatalf("expected exit 1, got %d (stderr=%q)", exitCode, stderr)
		}
		errRules := map[string]bool{}
		warnRules := map[string]bool{}
		for _, f := range rep.LintFindings {
			switch f.Severity {
			case spectrace.SeverityError:
				errRules[f.Rule] = true
			case "warning":
				warnRules[f.Rule] = true
			}
		}
		for _, wantErr := range []string{
			"sections-required",
			"requirement-title-unique",
			"scenario-required",
			"path-kebab-case",
			"path-leak",
			"secret-leak",
			"links-valid",
		} {
			if !errRules[wantErr] {
				t.Errorf("missing expected lint error rule %q in %+v", wantErr, rep.LintFindings)
			}
		}
		for _, wantWarn := range []string{
			"rfc2119-keyword",
			"scenario-markers-bold",
			"taxonomy-leaf-only",
			"taxonomy-depth",
		} {
			if !warnRules[wantWarn] {
				t.Errorf("missing expected lint warning rule %q in %+v", wantWarn, rep.LintFindings)
			}
		}
	})

	t.Run("strict-warnings promotes advisory warnings and waiver-category to error", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/core/spec.md"
		writeRepo(t, dir, map[string]string{
			specPath: "# Core\n\n## Purpose\nCore.\n\n## Requirements\n\n### Requirement: Core rule\nCore works.\n\n#### Scenario: ok\n- **WHEN** x\n- **THEN** y\n",
			waivers:  "[[waiver]]\nspec_ref = \"" + specPath + "#Core rule\"\nreason = \"uncategorized reason\"\n",
		})

		// Without --strict-warnings: exit 0 with warnings.
		rep, exitCode, stderr := runPythonChecker(t, py, script, dir,
			"--all", "--waiver-file", waivers, "--waiver-category", "external-repo:", "--json")
		if exitCode != spectrace.ExitClean {
			t.Fatalf("expected exit 0 without --strict-warnings, got %d (stderr=%q, lint=%+v)", exitCode, stderr, rep.LintFindings)
		}
		hasWaiverCat := false
		for _, f := range rep.LintFindings {
			if f.Rule == "waiver-category" && f.Severity == "warning" {
				hasWaiverCat = true
			}
		}
		if !hasWaiverCat {
			t.Fatalf("expected waiver-category warning, got %+v", rep.LintFindings)
		}

		// With --strict-warnings: exit 1.
		repStrict, exitStrict, _ := runPythonChecker(t, py, script, dir,
			"--all", "--waiver-file", waivers, "--waiver-category", "external-repo:", "--strict-warnings", "--json")
		if exitStrict != spectrace.ExitFindings || repStrict.ExitCode != spectrace.ExitFindings {
			t.Fatalf("expected exit 1 with --strict-warnings, got %d (report=%+v)", exitStrict, repStrict)
		}
	})

	t.Run("openspec/spec-check.toml discovery and precedence", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/core/spec.md"
		writeRepo(t, dir, map[string]string{
			specPath:             "# Core\n\n## Purpose\nCore.\n\n## Requirements\n\n### Requirement: Core rule\nCore SHALL work.\n\n#### Scenario: ok\n- **WHEN** x\n- **THEN** y\n",
			"tests/test_core.py": "# @spec-ref: " + specPath + "#Core rule\n",
			"openspec/spec-check.toml": "spec_glob = \"openspec/specs/**/spec.md\"\n" +
				"test_globs = [\"tests/**/test_*.py\"]\n" +
				"coverage_mode = \"all\"\n" +
				"require_every_spec = true\n",
			".agents/lifecycle.toml": "[spec_tests]\nenabled = false\n",
		})

		// openspec/spec-check.toml takes precedence over .agents/lifecycle.toml.
		rep, exitCode, stderr := runPythonChecker(t, py, script, dir, "--json")
		if exitCode != spectrace.ExitClean || !rep.Enabled || rep.Skipped || rep.CoverageMode != "all" || rep.RequirementsCovered != 1 {
			t.Fatalf("spec-check.toml discovery failed: exit=%d stderr=%q rep=%+v", exitCode, stderr, rep)
		}

		// Remove openspec/spec-check.toml -> falls back to .agents/lifecycle.toml [spec_tests] enabled = false -> skips cleanly.
		if err := os.Remove(filepath.Join(dir, "openspec", "spec-check.toml")); err != nil {
			t.Fatal(err)
		}
		repSkip, exitSkip, stderrSkip := runPythonChecker(t, py, script, dir, "--json")
		if exitSkip != spectrace.ExitClean || repSkip.Enabled || !repSkip.Skipped {
			t.Fatalf("expected skipped report from disabled lifecycle.toml, got exit=%d stderr=%q rep=%+v", exitSkip, stderrSkip, repSkip)
		}
	})

	t.Run("binary test fixture and invalid UTF-8 spec file do not crash", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/core/spec.md"
		writeRepo(t, dir, map[string]string{
			specPath:                       "# Core\n\n## Purpose\nCore \xff\xfe.\n\n## Requirements\n\n### Requirement: Core rule\nCore SHALL work.\n\n#### Scenario: ok\n- **WHEN** x\n- **THEN** y\n",
			"tests/test_core.py":           "# @spec-ref: " + specPath + "#Core rule\n",
			"tests/fixtures/test_logo.png": "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR",
		})

		goRes, err := spectrace.Check(spectrace.Options{
			FS:               os.DirFS(dir),
			SpecGlob:         spectrace.DefaultSpecGlob,
			TestGlobs:        []string{"tests/**/test_*.*"},
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if err != nil {
			t.Fatalf("Go Check failed: %v", err)
		}
		if goRes.ExitCode != spectrace.ExitClean || len(goRes.Findings) != 0 {
			t.Fatalf("Go Check expected clean 0 findings, got exit=%d findings=%+v", goRes.ExitCode, goRes.Findings)
		}

		rep, exitCode, stderr := runPythonChecker(t, py, script, dir,
			"--all", "--test-glob", "tests/**/test_*.*", "--json")
		if exitCode != spectrace.ExitClean || rep.ExitCode != spectrace.ExitClean || len(rep.Findings) != 0 {
			t.Fatalf("Python checker expected clean 0 findings, got exit=%d stderr=%q rep=%+v", exitCode, stderr, rep)
		}
	})

	t.Run("lint parity with non-LF separators and RE2 whitespace", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/sep/spec.md"
		writeRepo(t, dir, map[string]string{
			specPath: "# Sep Spec\r\n\r\n" +
				"## Purpose\n" +
				"Separators \u2028\u2029\u0085\x0b\x0c\x1c\x1d\x1e in purpose.\n\n" +
				"## Requirements\n\n" +
				"###\x0bRequirement: GhostVT\n\n" +
				"### Requirement: Alpha\x1cworks\n" +
				"Alpha SHALL work with /home/alice/secret.txt.\n",
		})

		goRep, err := speclint.Lint(dir, speclint.Options{})
		if err != nil {
			t.Fatalf("speclint.Lint error: %v", err)
		}
		pyRep, pyExit, stderr := runPythonChecker(t, py, script, dir, "--lint-only", "--json")
		if pyExit != goRep.ExitCode() {
			t.Fatalf("lint exit mismatch: python=%d (stderr=%q) go=%d", pyExit, stderr, goRep.ExitCode())
		}
		var goKeys, pyKeys []string
		for _, f := range goRep.Findings {
			if f.Severity == speclint.SeverityError {
				goKeys = append(goKeys, f.Rule+"|"+f.Path+"|"+strconv.Itoa(f.Line))
			}
		}
		for _, f := range pyRep.LintFindings {
			if f.Severity == spectrace.SeverityError {
				pyKeys = append(pyKeys, f.Rule+"|"+f.File+"|"+strconv.Itoa(f.Line))
			}
		}
		slices.Sort(goKeys)
		slices.Sort(pyKeys)
		if !slices.Equal(pyKeys, goKeys) {
			t.Fatalf("lint error findings mismatch:\npython: %v\ngo:     %v", pyKeys, goKeys)
		}
		if len(goKeys) != 2 {
			t.Fatalf("expected 2 lint errors (scenario-required + path-leak), got %v", goKeys)
		}
	})

	t.Run("CommonMark nested fences and tilde fences in requirementSpans", func(t *testing.T) {
		dir := t.TempDir()
		specPath := "openspec/specs/app/fences/spec.md"
		testPath := "tests/test_fences.py"
		parityGitInit(t, dir, map[string]string{
			specPath: "# Fences Spec\n\n" +
				"## Purpose\n\n" +
				"Inline ```code``` does not open a fence.\n\n" +
				"## Requirements\n\n" +
				"### Requirement: Outer rule\n\n" +
				"The system SHALL ignore nested fenced headings.\n\n" +
				"````markdown\n" +
				"```go\n" +
				"### Requirement: Ghost in four-backtick fence\n" +
				"```\n" +
				"````\n\n" +
				"~~~text\n" +
				"```\n" +
				"### Requirement: Ghost in tilde fence\n" +
				"~~~\n\n" +
				"### Requirement: After fences\n\n" +
				"The system SHALL parse requirements after fences close.\n",
			testPath: "# @spec-ref: openspec/specs/app/fences/spec.md#Outer rule\n" +
				"# @spec-ref: openspec/specs/app/fences/spec.md#After fences\n",
		})
		goRep, _ := assertGoPythonParity(t, py, script, dir, spectrace.Options{
			CoverageMode:     spectrace.CoverageAll,
			RequireEverySpec: true,
		})
		if goRep.ExitCode != spectrace.ExitClean || goRep.RequirementsTotal != 2 {
			t.Fatalf("expected clean report with 2 requirements, got %+v", goRep)
		}
	})

	t.Run("fail-closed walk on broken symlink", func(t *testing.T) {
		dir := t.TempDir()
		specDir := filepath.Join(dir, "openspec", "specs", "app", "broken")
		if err := os.MkdirAll(specDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(specDir, "missing.md"), filepath.Join(specDir, "spec.md")); err != nil {
			t.Fatal(err)
		}

		if _, err := spectrace.Check(spectrace.Options{
			FS:           os.DirFS(dir),
			CoverageMode: spectrace.CoverageAll,
		}); err == nil {
			t.Fatal("Go spectrace.Check succeeded on broken symlink, want error")
		}
		_, pyExit, pyErr := runPythonChecker(t, py, script, dir, "--no-lint", "--all", "--json")
		if pyExit != spectrace.ExitError {
			t.Fatalf("Python exit=%d (stderr=%q), want %d on broken symlink", pyExit, pyErr, spectrace.ExitError)
		}
	})

	t.Run("fail-closed walk on unreadable dir", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 permission enforcement requires non-root POSIX")
		}
		dir2 := t.TempDir()
		locked := filepath.Join(dir2, "openspec", "specs", "app", "locked")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		if _, err := spectrace.Check(spectrace.Options{
			FS:           os.DirFS(dir2),
			CoverageMode: spectrace.CoverageAll,
		}); err == nil {
			t.Fatal("Go spectrace.Check succeeded on chmod 000 dir, want error")
		}
		_, pyExit2, pyErr2 := runPythonChecker(t, py, script, dir2, "--no-lint", "--all", "--json")
		if pyExit2 != spectrace.ExitError {
			t.Fatalf("Python exit=%d (stderr=%q), want %d on chmod 000 dir", pyExit2, pyErr2, spectrace.ExitError)
		}
	})

	t.Run("Go test file with invalid UTF-8 or NUL byte emits parse finding (parity)", func(t *testing.T) {
		specPath := "openspec/specs/app/goenc/spec.md"
		testPath := "internal/goenc_test.go"
		specSrc := "# Go Encoding\n\n## Requirements\n\n### Requirement: Alpha\nAlpha SHALL work.\n"

		for _, tc := range []struct {
			name    string
			content string
		}{
			{
				name:    "invalid UTF-8",
				content: "package goenc_test\n\n// @spec-ref: " + specPath + "#Alpha\n// bad \xff\xfe bytes\nfunc TestAlpha() {}\n",
			},
			{
				name:    "NUL byte",
				content: "package goenc_test\n\n// @spec-ref: " + specPath + "#Alpha\n// nul \x00 byte\nfunc TestAlpha() {}\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				parityGitInit(t, dir, map[string]string{
					specPath: specSrc,
					testPath: tc.content,
				})
				goRep, pyRep := assertGoPythonParity(t, py, script, dir, spectrace.Options{
					TestGlobs:    []string{"internal/**/*_test.go"},
					CoverageMode: spectrace.CoverageAll,
				})
				if goRep.ExitCode != spectrace.ExitFindings {
					t.Fatalf("expected exit %d, got %d", spectrace.ExitFindings, goRep.ExitCode)
				}
				hasParse := false
				for _, f := range pyRep.Findings {
					if f.Rule == spectrace.RuleParse && f.File == testPath && f.Line == 0 && f.Message != "" {
						hasParse = true
					}
				}
				if !hasParse {
					t.Fatalf("expected parse finding for %s, got %+v", testPath, pyRep.Findings)
				}
			})
		}
	})

	t.Run("diff mode without diff_base falls back to origin/main", func(t *testing.T) {
		specPath := "openspec/specs/app/diffdefault/spec.md"
		testPath := "tests/test_diffdefault.py"
		baseSpec := "# Diff Default\n\n## Purpose\nDefault diff base.\n\n## Requirements\n\n### Requirement: Alpha\nAlpha SHALL work.\n\n#### Scenario: ok\n- **WHEN** x\n- **THEN** y\n"
		configTOML := "spec_glob = \"openspec/specs/**/spec.md\"\n" +
			"test_globs = [\"tests/**/test_*.py\"]\n" +
			"coverage_mode = \"diff\"\n" +
			"require_every_spec = false\n" +
			"lint = false\n"

		dir := t.TempDir()
		parityGitInit(t, dir, map[string]string{
			specPath:                   baseSpec,
			testPath:                   "# @spec-ref: " + specPath + "#Alpha\n",
			"openspec/spec-check.toml": configTOML,
		})

		// Without origin/main ref, diff mode must fail closed (exit 2) instead of failing open.
		_, pyExit, stderr := runPythonChecker(t, py, script, dir, "--no-lint", "--json")
		if pyExit != spectrace.ExitError || !strings.Contains(stderr, "origin/main") {
			t.Fatalf("expected exit %d mentioning origin/main when ref missing, got exit=%d stderr=%q",
				spectrace.ExitError, pyExit, stderr)
		}

		// Create refs/remotes/origin/main at base commit, then add an uncovered requirement on HEAD.
		g := spectrace.RepoGit(dir)
		if _, err := g("update-ref", "refs/remotes/origin/main", "HEAD"); err != nil {
			t.Fatalf("git update-ref origin/main: %v", err)
		}
		addedSpec := baseSpec + "\n### Requirement: Beta\nBeta SHALL work.\n\n#### Scenario: beta\n- **WHEN** b\n- **THEN** c\n"
		parityGitCommit(t, dir, map[string]string{
			specPath: addedSpec,
		}, "add uncovered Beta requirement")

		rep, pyExit2, stderr2 := runPythonChecker(t, py, script, dir, "--no-lint", "--json")
		if pyExit2 != spectrace.ExitFindings || rep.DiffBase != "origin/main" {
			t.Fatalf("expected exit %d with diff_base=origin/main, got exit=%d diff_base=%q stderr=%q rep=%+v",
				spectrace.ExitFindings, pyExit2, rep.DiffBase, stderr2, rep)
		}
		if len(rep.Findings) != 1 || rep.Findings[0].Rule != spectrace.RuleUncoveredRequirement || rep.Findings[0].SpecRef != specPath+"#Beta" {
			t.Fatalf("expected 1 uncovered-requirement finding for Beta, got %+v", rep.Findings)
		}
	})
}
