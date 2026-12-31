package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload"
)

const (
	specTestSpecPath = "openspec/specs/app/spec.md"
	specTestFile     = "tests/test_app.py"
	specTestBaseSpec = "# app Specification\n\n## Requirements\n\n### Requirement: Token rotation\nTokens rotate.\n"
	specTestAddedReq = "\n### Requirement: Session expiry\nSessions expire.\n"
)

// specTestRepo is a git repository on branch main with [spec_tests] enabled
// (unless disabled), one covered requirement and [worktree] base_ref = main,
// checked out on a "feature" branch. It returns the --repo / --state-dir
// argv prefix.
func specTestRepo(t *testing.T, specTests string) (string, []string) {
	t.Helper()
	repo, _ := homeGitRepo(t)
	gitIn(t, repo, "symbolic-ref", "HEAD", "refs/heads/main")
	writeStatusTiersFile(t, repo, ".agents/lotan.toml", "[worktree]\nbase_ref = \"main\"\n")
	writeStatusTiersFile(t, repo, ".agents/lifecycle.toml", specTests)
	writeStatusTiersFile(t, repo, specTestSpecPath, specTestBaseSpec)
	writeStatusTiersFile(t, repo, specTestFile, "# @spec-ref: "+specTestSpecPath+"#Token rotation\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")
	gitIn(t, repo, "checkout", "-q", "-b", "feature")
	return repo, []string{"--repo", repo, "--state-dir", t.TempDir()}
}

// specArgs is prefix plus rest in a fresh slice, so table rows never share a
// backing array.
func specArgs(prefix []string, rest ...string) []string {
	return append(append([]string{}, prefix...), rest...)
}

const specTestsEnabled = "[spec_tests]\nenabled = true\ntest_globs = [\"tests/**/*.py\"]\n"

// @spec-drift-reviewed: spec-standard-suite
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec check` enforces cross-language bidirectional spec-to-test traceability
func TestSpecCheckSkipsWhenDisabled(t *testing.T) {
	_, base := specTestRepo(t, "")
	code, out, errs := runCapture(t, specArgs(base, "spec", "check")...)
	if code != exitOK || errs != "" || !strings.Contains(out, "skipped") {
		t.Fatalf("text: code=%d out=%q err=%q", code, out, errs)
	}
	code, out, errs = runCapture(t, specArgs(base, "--json", "spec", "check")...)
	doc := decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.check/v1" || doc["enabled"] != false ||
		doc["skipped"] != true || doc["exit_code"] != float64(0) {
		t.Fatalf("json: code=%d doc=%v err=%q", code, doc, errs)
	}
	// An explicit strict flag runs the check even though [spec_tests] is off.
	code, out, _ = runCapture(t, specArgs(base, "spec", "check", "--all", "--json")...)
	if doc = decode(t, out); code != 1 || doc["skipped"] != false || doc["exit_code"] != float64(1) {
		t.Fatalf("--all: code=%d doc=%v", code, doc)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec check` enforces cross-language bidirectional spec-to-test traceability
func TestSpecCheckFlagsUncoveredRequirementThenPasses(t *testing.T) {
	repo, base := specTestRepo(t, specTestsEnabled)
	writeStatusTiersFile(t, repo, specTestSpecPath, specTestBaseSpec+specTestAddedReq)
	gitIn(t, repo, "commit", "-q", "-am", "add requirement")

	// The diff base defaults to [worktree] base_ref (main).
	code, out, errs := runCapture(t, specArgs(base, "spec", "check", "--json")...)
	doc := decode(t, out)
	findings, _ := doc["findings"].([]any)
	if code != 1 || errs != "" || doc["schema"] != "lotan.spec.check/v1" || doc["diff_base"] != "main" ||
		doc["exit_code"] != float64(1) || len(findings) != 1 ||
		findings[0].(map[string]any)["rule"] != "uncovered-requirement" {
		t.Fatalf("uncovered: code=%d doc=%v err=%q", code, doc, errs)
	}
	if code, out, _ = runCapture(t, specArgs(base, "spec", "check")...); code != 1 || !strings.Contains(out, "[uncovered-requirement]") {
		t.Fatalf("uncovered text: code=%d out=%q", code, out)
	}

	writeStatusTiersFile(t, repo, specTestFile, "# @spec-ref: "+specTestSpecPath+"#Token rotation\n# @spec-ref: "+specTestSpecPath+"#Session expiry\n")
	gitIn(t, repo, "commit", "-q", "-am", "cover requirement")
	code, out, errs = runCapture(t, specArgs(base, "spec", "check", "--diff-base", "main", "--json")...)
	if doc = decode(t, out); code != exitOK || errs != "" || doc["exit_code"] != float64(0) || len(doc["findings"].([]any)) != 0 {
		t.Fatalf("covered: code=%d doc=%v err=%q", code, doc, errs)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec check` enforces cross-language bidirectional spec-to-test traceability
func TestSpecCheckCLIOverridesWithoutLifecycleConfig(t *testing.T) {
	repo, _ := homeGitRepo(t)
	gitIn(t, repo, "symbolic-ref", "HEAD", "refs/heads/main")
	specPath := "openspec/specs/domain/cap/spec.md"
	writeStatusTiersFile(t, repo, specPath,
		"# Cap\n\n## Purpose\n\nCap.\n\n## Requirements\n\n"+
			"### Requirement: First\nFirst SHALL work.\n\n#### Scenario: One\n- **WHEN** called\n- **THEN** ok\n\n"+
			"### Requirement: Second\nSecond SHALL work.\n\n#### Scenario: Two\n- **WHEN** called\n- **THEN** ok\n\n"+
			"### Requirement: Waived\nWaived SHALL be tracked.\n\n#### Scenario: Three\n- **WHEN** called\n- **THEN** ok\n")
	writeStatusTiersFile(t, repo, "tests/test_one.py", "# @spec-ref: "+specPath+"#First\n")
	writeStatusTiersFile(t, repo, "extra/two.test.ts", "// @spec-ref: "+specPath+"#Second\n")
	writeStatusTiersFile(t, repo, "waivers.toml", "[[waiver]]\nspec_ref = \""+specPath+"#Waived\"\nreason = \"ci-workflow: verified in CI\"\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "init")

	base := []string{"--repo", repo, "--state-dir", t.TempDir()}
	// Without .agents/lifecycle.toml, --spec-glob + repeatable --test-glob + --waiver-file enables the check.
	code, out, errs := runCapture(t, specArgs(base, "spec", "check",
		"--spec-glob", "openspec/specs/**/spec.md",
		"--test-glob", "tests/**/*.py",
		"--test-glob", "extra/**/*.ts",
		"--waiver-file", "waivers.toml",
		"--all", "--json")...)
	doc := decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.check/v1" || doc["skipped"] != false ||
		doc["requirements_covered"] != float64(2) || doc["requirements_waived"] != float64(1) {
		t.Fatalf("overrides pass: code=%d doc=%v err=%q", code, doc, errs)
	}

	// Omitting --waiver-file leaves the third requirement uncovered (exit 1).
	code, out, errs = runCapture(t, specArgs(base, "spec", "check",
		"--spec-glob", "openspec/specs/**/spec.md",
		"--test-glob", "tests/**/*.py",
		"--test-glob", "extra/**/*.ts",
		"--all", "--json")...)
	doc = decode(t, out)
	if code != 1 || errs != "" || doc["exit_code"] != float64(1) {
		t.Fatalf("overrides uncovered: code=%d doc=%v err=%q", code, doc, errs)
	}

	// Invalid override flags exit 2.
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"empty spec-glob", specArgs(base, "spec", "check", "--spec-glob", "")},
		{"bad spec-glob", specArgs(base, "spec", "check", "--spec-glob", "../escape/*.md", "--all")},
		{"empty test-glob", specArgs(base, "spec", "check", "--test-glob", "")},
		{"empty waiver-file", specArgs(base, "spec", "check", "--waiver-file", "")},
	} {
		code, _, errs = runCapture(t, tc.argv...)
		if code != exitUsage || errs == "" {
			t.Errorf("%s: code=%d err=%q, want exit 2", tc.name, code, errs)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec check` enforces cross-language bidirectional spec-to-test traceability
func TestSpecCheckErrorsExitTwo(t *testing.T) {
	_, base := specTestRepo(t, specTestsEnabled)
	_, badBase := specTestRepo(t, "[spec_tests]\nenabled = true\ntest_globs = [\"tests/**/*.py\"]\ncoverage_mode = \"bogus\"\n")
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"no action", specArgs(base, "spec"), "spec: an action is required"},
		{"unknown action", specArgs(base, "spec", "bogus"), `spec: unknown action "bogus"`},
		{"unknown flag", specArgs(base, "spec", "check", "--bogus"), "unrecognized arguments"},
		{"positional", specArgs(base, "spec", "check", "extra"), "unrecognized arguments"},
		{"option-like diff base", specArgs(base, "spec", "check", "--diff-base=--output=x"), "--diff-base must name a git ref"},
		{"unknown git ref", specArgs(base, "spec", "check", "--diff-base", "no-such-ref"), "no-such-ref"},
		{"invalid config", specArgs(badBase, "spec", "check"), "coverage_mode"},
	} {
		code, out, errs := runCapture(t, tc.argv...)
		if code != exitUsage || !strings.Contains(errs, tc.want) || (tc.name != "unknown git ref" && out != "") {
			t.Errorf("%s: code=%d out=%q err=%q, want exit 2 with %q on stderr", tc.name, code, out, errs, tc.want)
		}
	}
	// A JSON consumer still gets a document naming the failure.
	code, out, _ := runCapture(t, specArgs(base, "--json", "spec", "check", "--diff-base", "no-such-ref")...)
	if doc := decode(t, out); code != exitUsage || doc["exit_code"] != float64(2) {
		t.Fatalf("json error: code=%d doc=%v", code, doc)
	}
	if code, out, errs := runCapture(t, specArgs(base, "spec", "--help")...); code != exitOK || errs != "" || !strings.Contains(out, "spec check") {
		t.Errorf("--help = %d out=%q err=%q", code, out, errs)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestSpecStandardsCommand(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	code, out, errs := runCapture(t, "spec", "standards", "--json")
	doc := decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.standards/v1" {
		t.Fatalf("standards json: code=%d doc=%v err=%q", code, doc, errs)
	}
	if sources, _ := doc["sources"].([]any); len(sources) == 0 {
		t.Fatalf("expected hydrated researchstd sources, got %v", doc["sources"])
	}
	if cats, _ := doc["waiver_categories"].([]any); len(cats) == 0 {
		t.Fatalf("expected waiver_categories, got %v", doc["waiver_categories"])
	}

	code, out, errs = runCapture(t, "spec", "standards")
	if code != exitOK || errs != "" || !strings.Contains(out, "waiver categories:") || !strings.Contains(out, "sections-required") {
		t.Fatalf("standards text: code=%d out=%q err=%q", code, out, errs)
	}

	overlayPath := filepath.Join(dir, "custom-standards.toml")
	overlay := "schema_version = 1\nwaiver_categories = [\"custom-cat:\"]\n"
	if err := os.WriteFile(overlayPath, []byte(overlay), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCapture(t, "spec", "standards", "--standards", overlayPath, "--json")
	doc = decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.standards/v1" {
		t.Fatalf("standards overlay: code=%d doc=%v err=%q", code, doc, errs)
	}
	cats, _ := doc["waiver_categories"].([]any)
	if len(cats) != 1 || cats[0] != "custom-cat:" {
		t.Fatalf("overlay waiver_categories = %v, want [custom-cat:]", cats)
	}

	badOverlay := filepath.Join(dir, "bad-standards.toml")
	if err := os.WriteFile(badOverlay, []byte("schema_version = 1\nunknown_key = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCapture(t, "spec", "standards", "--standards", badOverlay); code != exitUsage || errs == "" {
		t.Fatalf("bad overlay: code=%d err=%q, want exit 2", code, errs)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestSpecLintCommand(t *testing.T) {
	dir := t.TempDir()
	cleanSpec := filepath.Join(dir, "openspec", "specs", "domain", "cap", "spec.md")
	writeStatusTiersFile(t, dir, "openspec/specs/domain/cap/spec.md",
		"# Cap\n\n## Purpose\n\nDefines cap.\n\n## Requirements\n\n"+
			"### Requirement: Behavior\n\nIt SHALL behave.\n\n#### Scenario: Works\n\n- **WHEN** run\n- **THEN** ok\n")

	code, out, errs := runCapture(t, "spec", "lint", dir, "--json")
	doc := decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.lint/v1" || doc["errors"] != float64(0) {
		t.Fatalf("clean lint: code=%d doc=%v err=%q", code, doc, errs)
	}

	// Single-file mode also exits 0.
	if code, _, errs := runCapture(t, "spec", "lint", cleanSpec); code != exitOK || errs != "" {
		t.Fatalf("single-file lint: code=%d err=%q", code, errs)
	}

	// Introduce a locked error (missing ## Purpose).
	writeStatusTiersFile(t, dir, "openspec/specs/domain/cap/spec.md",
		"# Cap\n\n## Requirements\n\n### Requirement: Behavior\n\nIt SHALL behave.\n\n#### Scenario: Works\n\n- **WHEN** run\n- **THEN** ok\n")
	code, out, errs = runCapture(t, "spec", "lint", dir, "--json")
	doc = decode(t, out)
	if code != 1 || errs != "" || doc["schema"] != "lotan.spec.lint/v1" || doc["errors"] != float64(1) {
		t.Fatalf("broken lint: code=%d doc=%v err=%q", code, doc, errs)
	}

	// Missing path or empty --spec-glob exits 2.
	if code, _, _ := runCapture(t, "spec", "lint"); code != exitUsage {
		t.Fatalf("missing path: code=%d, want 2", code)
	}
	if code, _, _ := runCapture(t, "spec", "lint", dir, "--spec-glob", ""); code != exitUsage {
		t.Fatalf("empty --spec-glob: code=%d, want 2", code)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestSpecAuditCommand(t *testing.T) {
	targetRepo := t.TempDir()
	writeStatusTiersFile(t, targetRepo, "openspec/specs/domain/cap/spec.md",
		"# Cap\n\n## Purpose\n\nDefines cap.\n\n## Requirements\n\n"+
			"### Requirement: Behavior\n\nIt SHALL behave.\n\n#### Scenario: Works\n\n- **WHEN** run\n- **THEN** ok\n")

	// Place a waiver file in a separate caller cwd to verify relative
	// --waiver-file resolves against cwd, not targetRepo.
	callerDir := t.TempDir()
	writeStatusTiersFile(t, callerDir, "local-waivers.toml",
		"[[waiver]]\nspec_ref = \"openspec/specs/domain/cap/spec.md#Behavior\"\nreason = \"unclassified reason\"\n")
	t.Chdir(callerDir)

	code, out, errs := runCapture(t, "spec", "audit", targetRepo,
		"--waiver-file", "local-waivers.toml", "--rubric", "--json")
	doc := decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.audit/v1" ||
		doc["specs_total"] != float64(1) || doc["requirements_total"] != float64(1) || doc["scenarios_total"] != float64(1) {
		t.Fatalf("audit json: code=%d doc=%v err=%q", code, doc, errs)
	}
	if rubrics, _ := doc["rubrics"].([]any); len(rubrics) == 0 {
		t.Fatalf("expected rubric criteria with --rubric, got %v", doc["rubrics"])
	}
	if doc["warnings"] != float64(1) {
		t.Fatalf("expected 1 waiver-category warning from cwd-relative waiver file, got doc=%v", doc)
	}

	// Promote waiver-category to error via overlay -> exit 1.
	overlayPath := filepath.Join(callerDir, "strict.toml")
	if err := os.WriteFile(overlayPath, []byte(
		"schema_version = 1\n[[overrides]]\nid = \"waiver-category\"\naction = \"error\"\nreason = \"require category\"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCapture(t, "spec", "audit", targetRepo,
		"--standards", overlayPath, "--waiver-file", "local-waivers.toml", "--json")
	doc = decode(t, out)
	if code != 1 || errs != "" || doc["errors"] != float64(1) {
		t.Fatalf("strict audit: code=%d doc=%v err=%q", code, doc, errs)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestSpecExportCheckerCommand(t *testing.T) {
	embedded, ok, err := payload.Entry(".lotan/scripts/spec_check.py")
	if err != nil || !ok {
		t.Fatalf("payload.Entry(.lotan/scripts/spec_check.py): ok=%v err=%v", ok, err)
	}

	repo := t.TempDir()
	t.Chdir(repo)

	// --check before export reports missing and exits 1.
	code, out, errs := runCapture(t, "spec", "export-checker", "--check", "--json")
	doc := decode(t, out)
	if code != 1 || errs != "" || doc["schema"] != "lotan.spec.export-checker/v1" || doc["status"] != "missing" {
		t.Fatalf("--check missing: code=%d doc=%v err=%q", code, doc, errs)
	}

	// Export with --init-config writes scripts/spec_check.py and openspec/spec-check.toml
	// and never touches .github/.
	code, out, errs = runCapture(t, "spec", "export-checker", "--init-config", "--json")
	doc = decode(t, out)
	if code != exitOK || errs != "" || doc["schema"] != "lotan.spec.export-checker/v1" ||
		doc["status"] != "written" || doc["out"] != "scripts/spec_check.py" ||
		doc["config_path"] != "openspec/spec-check.toml" || !strings.Contains(doc["ci_snippet"].(string), "python3 scripts/spec_check.py") {
		t.Fatalf("export --init-config: code=%d doc=%v err=%q", code, doc, errs)
	}
	if _, err := os.Stat(filepath.Join(repo, ".github")); !os.IsNotExist(err) {
		t.Fatalf("export-checker must never touch .github/, got stat err=%v", err)
	}
	diskScript, err := os.ReadFile(filepath.Join(repo, "scripts", "spec_check.py"))
	if err != nil || !bytes.Equal(diskScript, embedded) {
		t.Fatalf("exported script does not match embedded payload (err=%v)", err)
	}
	info, err := os.Stat(filepath.Join(repo, "scripts", "spec_check.py"))
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("exported script should be executable, mode=%v err=%v", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(repo, "openspec", "spec-check.toml")); err != nil {
		t.Fatalf("expected openspec/spec-check.toml: %v", err)
	}

	// --check now matches and exits 0.
	code, out, errs = runCapture(t, "spec", "export-checker", "--check", "--json")
	doc = decode(t, out)
	if code != exitOK || errs != "" || doc["status"] != "ok" {
		t.Fatalf("--check ok: code=%d doc=%v err=%q", code, doc, errs)
	}

	// Overwrite without --force is refused (exit 2).
	if code, _, errs = runCapture(t, "spec", "export-checker"); code != exitUsage || !strings.Contains(errs, "--force") {
		t.Fatalf("overwrite without --force: code=%d err=%q, want exit 2", code, errs)
	}

	// Drift detection: modify script -> --check exits 1 with status=drifted.
	if err := os.WriteFile(filepath.Join(repo, "scripts", "spec_check.py"), append(diskScript, '\n'), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCapture(t, "spec", "export-checker", "--check", "--json")
	doc = decode(t, out)
	if code != 1 || errs != "" || doc["status"] != "drifted" {
		t.Fatalf("--check drifted: code=%d doc=%v err=%q", code, doc, errs)
	}

	// --force restores script and overwrites config cleanly.
	code, out, errs = runCapture(t, "spec", "export-checker", "--init-config", "--force")
	if code != exitOK || errs != "" || !strings.Contains(out, "GitHub Actions CI snippet") {
		t.Fatalf("--force text: code=%d out=%q err=%q", code, out, errs)
	}

	// Path traversal and invalid flag combinations exit 2.
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"parent traversal", []string{"spec", "export-checker", "--out", "../escape.py"}},
		{"absolute path", []string{"spec", "export-checker", "--out", "/tmp/escape.py"}},
		{"check with init-config", []string{"spec", "export-checker", "--check", "--init-config"}},
	} {
		if code, _, errs := runCapture(t, tc.argv...); code != exitUsage || errs == "" {
			t.Errorf("%s: code=%d err=%q, want exit 2", tc.name, code, errs)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestSpecExportCheckerRefusesDanglingSymlinkOut(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	t.Chdir(repo)

	if err := os.MkdirAll(filepath.Join(repo, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	outsidePayload := filepath.Join(outside, "payload.py")
	if err := os.Symlink(outsidePayload, filepath.Join(repo, "scripts", "spec_check.py")); err != nil {
		t.Fatal(err)
	}

	code, _, errs := runCapture(t, "spec", "export-checker", "--out", "scripts/spec_check.py", "--force", "--json")
	if code != exitUsage || !strings.Contains(errs, "symlink") {
		t.Fatalf("dangling --out symlink: code=%d err=%q, want exit 2 mentioning symlink", code, errs)
	}
	if _, err := os.Stat(outsidePayload); !os.IsNotExist(err) {
		t.Fatalf("expected nothing written outside repo, got stat err=%v", err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestSpecExportCheckerRefusesDanglingSymlinkInitConfig(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	t.Chdir(repo)

	if err := os.MkdirAll(filepath.Join(repo, "openspec"), 0o755); err != nil {
		t.Fatal(err)
	}
	outsideCfg := filepath.Join(outside, "cfg.toml")
	if err := os.Symlink(outsideCfg, filepath.Join(repo, "openspec", "spec-check.toml")); err != nil {
		t.Fatal(err)
	}

	code, _, errs := runCapture(t, "spec", "export-checker", "--init-config", "--force", "--json")
	if code != exitUsage || !strings.Contains(errs, "symlink") {
		t.Fatalf("dangling --init-config symlink: code=%d err=%q, want exit 2 mentioning symlink", code, errs)
	}
	if _, err := os.Stat(outsideCfg); !os.IsNotExist(err) {
		t.Fatalf("expected nothing written outside repo, got stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "scripts", "spec_check.py")); !os.IsNotExist(err) {
		t.Fatalf("expected script not to be written when config target is refused, got stat err=%v", err)
	}
}
