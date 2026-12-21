package cli

import (
	"strings"
	"testing"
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

func TestSpecCheckFlagsDanglingReference(t *testing.T) {
	repo, base := specTestRepo(t, specTestsEnabled)
	writeStatusTiersFile(t, repo, specTestFile, "# @spec-ref: "+specTestSpecPath+"#Token rotation\n# @spec-ref: "+specTestSpecPath+"#No such requirement\n")
	code, out, _ := runCapture(t, specArgs(base, "spec", "check", "--json")...)
	if doc := decode(t, out); code != 1 || !strings.Contains(out, `"dangling-ref"`) || doc["exit_code"] != float64(1) {
		t.Fatalf("dangling: code=%d doc=%v", code, doc)
	}
}

func TestSpecCheckErrorsExitTwo(t *testing.T) {
	_, base := specTestRepo(t, specTestsEnabled)
	_, badBase := specTestRepo(t, "[spec_tests]\nenabled = true\ntest_globs = [\"tests/**/*.py\"]\ncoverage_mode = \"bogus\"\n")
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"no action", specArgs(base, "spec"), "spec: an action is required"},
		{"unknown action", specArgs(base, "spec", "audit"), `spec: unknown action "audit"`},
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
