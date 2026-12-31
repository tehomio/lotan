package spectrace_test

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/spectrace"
)

const (
	authSpec    = "openspec/specs/app/auth/spec.md"
	billingSpec = "openspec/specs/app/billing/spec.md"
	nestedSpec  = "openspec/specs/app/a/b/c/spec.md"
	pyTest      = "tests/test_auth.py"
	tsTest      = "web/auth.test.ts"
	rsTest      = "src/auth_test.rs"
	sqlTest     = "db/billing_test.sql"
	goTest      = "internal/itest/seam_auth_test.go"
	htmlTest    = "web/banner.test.html"
	waivers     = ".agents/spec-waivers.toml"
	delta       = "openspec/changes/next/specs/app/auth/spec.md"
)

// testGlobs cover every fixture language.
var testGlobs = []string{"tests/**/test_*.py", "web/**/*.test.*", "src/**/*_test.rs", "db/*_test.sql", "internal/itest/*_test.go"}

const authSrc = `# auth Specification

## Purpose
Auth.

## Requirements

### Requirement: Token rotation
Tokens rotate.

#### Scenario: rotate
- **WHEN** x
- **THEN** y

### Requirement: External IdP
The IdP lives elsewhere.

### Requirement: Session expiry
Sessions expire.

` + "```md\n### Requirement: Fenced example\n```\n" + `
### Requirement: Login audit
Logins are audited.

### Requirement: Password reset
Passwords reset.

### Requirement: Login banner
A banner shows.
`

const billingSrc = `# billing Specification

## Requirements

### Requirement: Invoice totals
Totals add up.
`

const nestedSrc = `# c Specification

## Requirements

### Requirement: Deep nested
Nested four levels.
`

const goSrc = `package itest_test

import (
	"testing"

	"example.com/app/internal/itest"
)

func TestLoginAudit(t *testing.T) {
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-AUTH-01",
		Boundary: "conductor",
		SpecRefs: []string{"openspec/specs/app/auth/spec.md#Login audit"},
	})
	_ = ctx
	_ = "// @spec-ref: openspec/specs/app/auth/spec.md#Ghost in a string"
}
`

// baseRepo is a repository whose every requirement is linked or waived, one
// language per requirement.
func baseRepo() map[string]string {
	return map[string]string{
		authSpec:    authSrc,
		billingSpec: billingSrc,
		nestedSpec:  nestedSrc,
		pyTest:      "import pytest\n\n# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation\ndef test_rotation():\n    assert \"# @spec-ref: openspec/specs/app/auth/spec.md#Ghost\"\n",
		tsTest: "// @spec-waiver: openspec/specs/app/auth/spec.md#External IdP | verified in IdP repo\n" +
			"/*\n * @spec-ref: openspec/specs/app/auth/spec.md#Password reset\n */\ntest('reset', () => {});\n",
		rsTest:   "#[test]\n/// @spec-ref: openspec/specs/app/auth/spec.md#Session   expiry\nfn expires() {}\n",
		sqlTest:  "-- @spec-ref: openspec/specs/app/billing/spec.md#Invoice totals\nSELECT 1;\n",
		goTest:   goSrc,
		htmlTest: "<!-- @spec-ref: openspec/specs/app/auth/spec.md#Login banner -->\n<!-- @spec-ref: openspec/specs/app/a/b/c/spec.md#Deep nested -->\n<p>banner</p>\n",
	}
}

func with(base map[string]string, edits map[string]string) map[string]string {
	out := map[string]string{}
	for p, s := range base {
		out[p] = s
	}
	for p, s := range edits {
		if s == "" {
			delete(out, p)
			continue
		}
		out[p] = s
	}
	return out
}

func writeRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, s := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func check(t *testing.T, dir string, o spectrace.Options) spectrace.Report {
	t.Helper()
	o.FS = os.DirFS(dir)
	o.Git = spectrace.RepoGit(dir)
	if o.TestGlobs == nil {
		o.TestGlobs = testGlobs
	}
	r, err := spectrace.Check(o)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if r.Schema != spectrace.Schema || !r.Enabled || r.Skipped {
		t.Fatalf("report header = %q enabled=%v skipped=%v", r.Schema, r.Enabled, r.Skipped)
	}
	return r
}

// summary renders each finding as "<rule> <spec_ref or file>".
func summary(r spectrace.Report) []string {
	out := []string{}
	for _, f := range r.Findings {
		what := f.SpecRef
		if what == "" {
			what = f.File
		}
		out = append(out, f.Rule+" "+what)
	}
	return out
}

func wantFindings(t *testing.T, r spectrace.Report, want []string) {
	t.Helper()
	got := summary(r)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	wantExit := spectrace.ExitClean
	if len(want) > 0 {
		wantExit = spectrace.ExitFindings
	}
	if r.ExitCode != wantExit {
		t.Fatalf("exit code = %d, want %d", r.ExitCode, wantExit)
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor
func TestCheckResolvesBindingsInEveryLanguage(t *testing.T) {
	dir := t.TempDir()
	writeRepo(t, dir, baseRepo())
	r := check(t, dir, spectrace.Options{CoverageMode: spectrace.CoverageAll, RequireEverySpec: true})
	wantFindings(t, r, nil)
	// Eight requirements across two 2-level specs and one 4-level nested spec
	// (the fenced heading is not one): seven linked from Python, TypeScript
	// block comment, Rust, SQL, Go Register and HTML, one waived from
	// TypeScript; the string-literal annotations bind nothing.
	if r.RequirementsTotal != 8 || r.RequirementsCovered != 7 || r.RequirementsWaived != 1 ||
		r.SpecsTotal != 3 || r.SpecsCovered != 3 || r.SpecsWaived != 0 {
		t.Fatalf("counters = %+v", r)
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor
func TestCheckReportsTestToSpecAndCoverageFindings(t *testing.T) {
	const searchSpec = "openspec/specs/app/search/spec.md"
	const dashSpec = "openspec/specs/app/dashboard/spec.md"
	const dashSrc = "# dashboard\n\n## Requirements\n\n### Requirement: Fleet panel\nx\n\n### Requirement: Alert panel\ny\n"
	const fullWaiver = "[[waiver]]\nspec_ref = \"" + dashSpec + "#Fleet panel\"\nreason = \"external-repo: lives in tevel\"\n\n" +
		"[[waiver]]\nspec_ref = \"" + dashSpec + "#Alert panel\"\nreason = \"external-repo: lives in tevel\"\n"
	for _, tc := range []struct {
		name  string
		edits map[string]string
		o     spectrace.Options
		want  []string
	}{
		{"dangling Python ref", map[string]string{pyTest: "# @spec-ref: openspec/specs/app/auth/spec.md#Token rotations\n# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation\n"},
			spectrace.Options{}, []string{"dangling-ref " + authSpec + "#Token rotations"}},
		{"ref to a fenced heading", map[string]string{sqlTest: "-- @spec-ref: openspec/specs/app/billing/spec.md#Invoice totals\n-- @spec-ref: openspec/specs/app/auth/spec.md#Fenced example\n"},
			spectrace.Options{}, []string{"dangling-ref " + authSpec + "#Fenced example"}},
		{"ref to a missing spec file", map[string]string{rsTest: "// @spec-ref: openspec/specs/app/nope/spec.md#Session expiry\n// @spec-ref: openspec/specs/app/auth/spec.md#Session expiry\n"},
			spectrace.Options{}, []string{"dangling-ref openspec/specs/app/nope/spec.md#Session expiry"}},
		{"malformed Go SpecRef", map[string]string{goTest: strings.Replace(goSrc, "spec.md#Login audit\"}", "spec.md#Login audit\", \"no-hash\"}", 1)},
			spectrace.Options{}, []string{"dangling-ref no-hash"}},
		{"dangling waiver", map[string]string{tsTest: "// @spec-waiver: openspec/specs/app/auth/spec.md#External IdPs | gone\n"},
			spectrace.Options{}, []string{"dangling-ref " + authSpec + "#External IdPs"}},
		{"empty-reason waiver annotation", map[string]string{tsTest: strings.Replace(baseRepo()[tsTest], "| verified in IdP repo", "|  ", 1)},
			spectrace.Options{}, []string{"invalid-waiver " + authSpec + "#External IdP"}},
		{"waiver annotation without a reason separator", map[string]string{tsTest: strings.Replace(baseRepo()[tsTest], " | verified in IdP repo", "", 1)},
			spectrace.Options{}, []string{"invalid-waiver " + authSpec + "#External IdP"}},
		{"empty-reason and duplicate waiver-file entries", map[string]string{waivers: "[[waiver]]\nspec_ref = \"" + authSpec + "#Token rotation\"\nreason = \"\"\n\n" +
			"[[waiver]]\nspec_ref = \"" + authSpec + "#Login audit\"\nreason = \"x\"\n\n[[waiver]]\nspec_ref = \"" + authSpec + "#Login audit\"\nreason = \"y\"\n"},
			spectrace.Options{WaiverFile: waivers}, []string{"invalid-waiver " + authSpec + "#Token rotation", "invalid-waiver " + authSpec + "#Login audit"}},
		{"dangling waiver-file entry", map[string]string{waivers: "[[waiver]]\nspec_ref = \"" + authSpec + "#Nope\"\nreason = \"x\"\n"},
			spectrace.Options{WaiverFile: waivers}, []string{"dangling-ref " + authSpec + "#Nope"}},
		{"empty drift review", map[string]string{sqlTest: baseRepo()[sqlTest] + "-- @spec-drift-reviewed:\n"},
			spectrace.Options{}, []string{"invalid-annotation " + sqlTest}},
		{"uncovered requirement in all mode", map[string]string{rsTest: "#[test]\nfn expires() {}\n"},
			spectrace.Options{CoverageMode: spectrace.CoverageAll}, []string{"uncovered-requirement " + authSpec + "#Session expiry"}},
		{"diff mode without a diff base checks no coverage", map[string]string{rsTest: "#[test]\nfn expires() {}\n"},
			spectrace.Options{}, nil},
		{"0%-covered spec file under require_every_spec", map[string]string{searchSpec: "# search\n\n### Requirement: Ranked results\nx\n"},
			spectrace.Options{RequireEverySpec: true}, []string{"uncovered-spec-file " + searchSpec}},
		{"fully waived external spec satisfies require_every_spec", map[string]string{dashSpec: dashSrc, waivers: fullWaiver},
			spectrace.Options{RequireEverySpec: true, WaiverFile: waivers}, nil},
		{"partly waived external spec fails require_every_spec", map[string]string{dashSpec: dashSrc, waivers: fullWaiver[:strings.Index(fullWaiver, "\n\n")+1]},
			spectrace.Options{RequireEverySpec: true, WaiverFile: waivers}, []string{"uncovered-spec-file " + dashSpec}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRepo(t, dir, with(baseRepo(), tc.edits))
			wantFindings(t, check(t, dir, tc.o), tc.want)
		})
	}
}

func TestCheckCountsAFullyWaivedSpecFile(t *testing.T) {
	const dashSpec = "openspec/specs/app/dashboard/spec.md"
	dir := t.TempDir()
	writeRepo(t, dir, with(baseRepo(), map[string]string{
		dashSpec: "# dashboard\n\n### Requirement: Fleet panel\nx\n",
		waivers:  "[[waiver]]\nspec_ref = \"" + dashSpec + "#Fleet panel\"\nreason = \"external-repo: tevel\"\n",
	}))
	r := check(t, dir, spectrace.Options{CoverageMode: spectrace.CoverageAll, RequireEverySpec: true, WaiverFile: waivers})
	wantFindings(t, r, nil)
	if r.SpecsTotal != 4 || r.SpecsCovered != 3 || r.SpecsWaived != 1 || r.RequirementsWaived != 2 {
		t.Fatalf("counters = %+v", r)
	}
}

// gitRepo commits files on main and checks out a feature branch.
func gitRepo(t *testing.T, files map[string]string) (string, func(args ...string)) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeRepo(t, dir, files)
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	git("checkout", "-q", "-b", "feature")
	return dir, git
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor
func TestCheckAgainstADiffBase(t *testing.T) {
	modified := strings.Replace(authSrc, "Tokens rotate.", "Tokens rotate hourly.", 1)
	reviewedPy := "# @spec-drift-reviewed: lotan-abc\n" + baseRepo()[pyTest]
	for _, tc := range []struct {
		name  string
		base  map[string]string // overrides committed on main
		edits map[string]string // committed on the feature branch
		want  []string
	}{
		{"added requirement without a test", nil, map[string]string{authSpec: authSrc + "\n### Requirement: Refresh tokens\nx\n"},
			[]string{"uncovered-requirement " + authSpec + "#Refresh tokens"}},
		{"added requirement with a test", nil, map[string]string{authSpec: authSrc + "\n### Requirement: Refresh tokens\nx\n",
			pyTest: baseRepo()[pyTest] + "# @spec-ref: openspec/specs/app/auth/spec.md#Refresh tokens\n"}, nil},
		{"modified requirement, test file unchanged", nil, map[string]string{authSpec: modified},
			[]string{"spec-drift " + authSpec + "#Token rotation"}},
		{"modified requirement, test file changed", nil, map[string]string{authSpec: modified, pyTest: baseRepo()[pyTest] + "# more\n"}, nil},
		{"modified requirement, unchanged test file drift-reviewed", map[string]string{pyTest: reviewedPy}, map[string]string{authSpec: modified}, nil},
		{"modified requirement bound by Go Register, file unchanged", nil,
			map[string]string{authSpec: strings.Replace(authSrc, "Logins are audited.", "Logins are audited twice.", 1)},
			[]string{"spec-drift " + authSpec + "#Login audit"}},
		{"modified requirement bound by Go Register, itaudit drift-reviewed", map[string]string{goTest: strings.Replace(goSrc, "\tctx :=", "\t// itaudit:drift-reviewed=lotan-abc\n\tctx :=", 1)},
			map[string]string{authSpec: strings.Replace(authSrc, "Logins are audited.", "Logins are audited twice.", 1)}, nil},
		{"modified requirement covered only by a waiver", nil,
			map[string]string{authSpec: strings.Replace(authSrc, "The IdP lives elsewhere.", "The IdP lives in another repo.", 1)}, nil},
		{"removed requirement still referenced", nil,
			map[string]string{authSpec: strings.Replace(authSrc, "### Requirement: Session expiry\nSessions expire.\n\n", "", 1)},
			[]string{"spec-drift " + authSpec + "#Session expiry"}},
		{"planning delta adds an unlinked requirement", nil,
			map[string]string{delta: "## ADDED Requirements\n\n### Requirement: MFA enrollment\nx\n"}, nil},
		{"planning delta modifies a requirement whose test file is unchanged", nil,
			map[string]string{delta: "## MODIFIED Requirements\n\n### Requirement: Token rotation\nTokens rotate hourly.\n"}, nil},
		{"planning delta removes a referenced requirement", nil,
			map[string]string{delta: "## REMOVED Requirements\n\n### Requirement: Token rotation\n"}, nil},
		{"planning delta, test binds it by its canonical path", nil,
			map[string]string{delta: "## ADDED Requirements\n\n### Requirement: MFA enrollment\nx\n",
				rsTest: baseRepo()[rsTest] + "// @spec-ref: openspec/specs/app/auth/spec.md#MFA enrollment\n"}, nil},
		{"planning delta alongside a canonical addition and a canonical drift", nil,
			map[string]string{delta: "## ADDED Requirements\n\n### Requirement: MFA enrollment\nx\n",
				authSpec: modified + "\n### Requirement: Refresh tokens\nx\n"},
			[]string{"uncovered-requirement " + authSpec + "#Refresh tokens", "spec-drift " + authSpec + "#Token rotation"}},
		{"planning delta REMOVED does not mask an uncovered canonical addition", nil,
			map[string]string{delta: "## REMOVED Requirements\n\n### Requirement: Refresh tokens\n",
				authSpec: authSrc + "\n### Requirement: Refresh tokens\nx\n"},
			[]string{"uncovered-requirement " + authSpec + "#Refresh tokens"}},
		{"archived delta is ignored", nil,
			map[string]string{"openspec/changes/archive/2026-01-01-old/specs/app/auth/spec.md": "## ADDED Requirements\n\n### Requirement: Old thing\nx\n"}, nil},
		{"nested 4-level spec drift and uncovered addition", nil,
			map[string]string{nestedSpec: strings.Replace(nestedSrc, "Nested four levels.", "Nested revised.", 1) + "\n### Requirement: Deep nested extra\nExtra.\n"},
			[]string{"spec-drift " + nestedSpec + "#Deep nested", "uncovered-requirement " + nestedSpec + "#Deep nested extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, git := gitRepo(t, with(baseRepo(), tc.base))
			writeRepo(t, dir, tc.edits)
			git("add", "-A")
			git("commit", "-q", "-m", "change")
			wantFindings(t, check(t, dir, spectrace.Options{DiffBase: "main"}), tc.want)
		})
	}
}

// An unarchived planning delta describes work not built yet: in either
// coverage mode, with or without a diff base, it neither makes a new capability
// an uncovered spec file, nor adds an uncovered requirement, nor (via REMOVED)
// un-waives or drops an existing one. Only the canonical specs are counted.
// @spec-ref: openspec/specs/lotan/testing/spec.md#Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor
func TestCheckCoverageIgnoresUnarchivedPlanningDeltas(t *testing.T) {
	const dashSpec = "openspec/specs/app/dashboard/spec.md"
	const dashDelta = "openspec/changes/next/specs/app/dashboard/spec.md"
	newDelta := "openspec/changes/next/specs/app/mfa/spec.md"
	added := func(title string) string { return "## ADDED Requirements\n\n### Requirement: " + title + "\nx\n" }
	repo := with(baseRepo(), map[string]string{
		dashSpec: "# dashboard\n\n### Requirement: Fleet panel\nx\n",
		waivers:  "[[waiver]]\nspec_ref = \"" + dashSpec + "#Fleet panel\"\nreason = \"external-repo: tevel\"\n",
	})
	dir, git := gitRepo(t, repo)
	removed := "## REMOVED Requirements\n\n### Requirement: Fleet panel\n"
	writeRepo(t, dir, map[string]string{newDelta: added("MFA enrollment"), dashDelta: added("Alert panel") + removed})
	git("add", "-A")
	git("commit", "-q", "-m", "plan")
	diff := spectrace.Options{DiffBase: "main", RequireEverySpec: true, WaiverFile: waivers}
	noBase := diff
	noBase.DiffBase = ""
	all := noBase
	all.CoverageMode = spectrace.CoverageAll
	allDiff := diff
	allDiff.CoverageMode = spectrace.CoverageAll
	for name, o := range map[string]spectrace.Options{"diff": diff, "diff without a base": noBase, "all": all, "all with a base": allDiff} {
		t.Run(name, func(t *testing.T) {
			r := check(t, dir, o)
			wantFindings(t, r, nil)
			if r.RequirementsTotal != 9 || r.RequirementsCovered != 7 || r.RequirementsWaived != 2 ||
				r.SpecsTotal != 4 || r.SpecsCovered != 3 || r.SpecsWaived != 1 {
				t.Fatalf("counters = %+v", r)
			}
		})
	}
	// Synced into the canonical spec, the same requirement is counted and,
	// unlinked, fails the full-tree audit.
	writeRepo(t, dir, map[string]string{dashSpec: "# dashboard\n\n### Requirement: Fleet panel\nx\n\n### Requirement: Alert panel\nx\n"})
	git("add", "-A")
	git("commit", "-q", "-m", "sync")
	wantFindings(t, check(t, dir, all), []string{"uncovered-requirement " + dashSpec + "#Alert panel", "uncovered-spec-file " + dashSpec})
}

func TestCheckRefusesWhatItCannotCheck(t *testing.T) {
	dir, _ := gitRepo(t, with(baseRepo(), map[string]string{waivers: "[[waiver]]\nspec_ref = \"x#y\"\nreason = \"z\"\nexpires = \"never\"\n"}))
	for _, tc := range []struct {
		name string
		o    spectrace.Options
	}{
		{"unknown diff base", spectrace.Options{DiffBase: "no-such-ref"}},
		{"unknown coverage mode", spectrace.Options{CoverageMode: "some"}},
		{"climbing test glob", spectrace.Options{TestGlobs: []string{"../*_test.go"}}},
		{"missing waiver file", spectrace.Options{WaiverFile: "nope.toml"}},
		{"waiver file with an unknown key", spectrace.Options{WaiverFile: waivers}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.FS, tc.o.Git = os.DirFS(dir), spectrace.RepoGit(dir)
			if tc.o.TestGlobs == nil {
				tc.o.TestGlobs = testGlobs
			}
			r, err := spectrace.Check(tc.o)
			if err == nil || r.ExitCode != spectrace.ExitError {
				t.Fatalf("Check = exit %d, err %v; want exit %d and an error", r.ExitCode, err, spectrace.ExitError)
			}
		})
	}
}

func TestCheckReportIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	writeRepo(t, dir, with(baseRepo(), map[string]string{
		pyTest: "# @spec-ref: openspec/specs/app/auth/spec.md#B\n# @spec-ref: openspec/specs/app/auth/spec.md#A\n",
		rsTest: "// @spec-ref: openspec/specs/app/auth/spec.md#C\n",
	}))
	want := []string{
		"uncovered-requirement " + authSpec + "#Token rotation",
		"uncovered-requirement " + authSpec + "#Session expiry",
		"dangling-ref " + authSpec + "#C",
		"dangling-ref " + authSpec + "#B",
		"dangling-ref " + authSpec + "#A",
	}
	for range 3 {
		if got := summary(check(t, dir, spectrace.Options{CoverageMode: spectrace.CoverageAll})); !slices.Equal(got, want) {
			t.Fatalf("findings:\n%s\nwant, in order:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// @spec-drift-reviewed: spec-standard-suite
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec check` enforces cross-language bidirectional spec-to-test traceability
func TestCheckReportsDuplicateRequirements(t *testing.T) {
	const dupSpec = "openspec/specs/app/dup/spec.md"
	const dupTest = "tests/test_dup.py"

	t.Run("exact duplicate heading", func(t *testing.T) {
		dir := t.TempDir()
		writeRepo(t, dir, map[string]string{
			dupSpec: "# dup\n\n## Requirements\n\n### Requirement: Token rotation\nFirst.\n\n### Requirement: Token rotation\nSecond.\n",
			dupTest: "# @spec-ref: " + dupSpec + "#Token rotation\n",
		})
		r := check(t, dir, spectrace.Options{CoverageMode: spectrace.CoverageAll})
		if r.ExitCode != spectrace.ExitFindings || len(r.Findings) != 1 {
			t.Fatalf("exit=%d findings=%+v, want 1 duplicate-requirement finding", r.ExitCode, r.Findings)
		}
		f := r.Findings[0]
		if f.Severity != spectrace.SeverityError || f.Rule != spectrace.RuleDuplicateRequirement ||
			f.File != dupSpec || f.Line != 8 || f.SpecRef != dupSpec+"#Token rotation" {
			t.Fatalf("finding = %+v, want error duplicate-requirement at %s:8 for %s#Token rotation", f, dupSpec, dupSpec)
		}
	})

	t.Run("whitespace-normalized duplicate heading", func(t *testing.T) {
		dir := t.TempDir()
		writeRepo(t, dir, map[string]string{
			dupSpec: "# dup\n\n## Requirements\n\n### Requirement: Token rotation\nFirst.\n\n### Requirement:   Token\t  rotation  \nSecond.\n",
			dupTest: "# @spec-ref: " + dupSpec + "#Token rotation\n",
		})
		r := check(t, dir, spectrace.Options{CoverageMode: spectrace.CoverageAll})
		if r.ExitCode != spectrace.ExitFindings || len(r.Findings) != 1 {
			t.Fatalf("exit=%d findings=%+v, want 1 duplicate-requirement finding", r.ExitCode, r.Findings)
		}
		f := r.Findings[0]
		if f.Severity != spectrace.SeverityError || f.Rule != spectrace.RuleDuplicateRequirement ||
			f.File != dupSpec || f.Line != 8 || f.SpecRef != dupSpec+"#Token rotation" {
			t.Fatalf("finding = %+v, want error duplicate-requirement at %s:8 for %s#Token rotation", f, dupSpec, dupSpec)
		}
	})

	t.Run("duplicate heading inside fenced code block is ignored", func(t *testing.T) {
		dir := t.TempDir()
		writeRepo(t, dir, map[string]string{
			dupSpec: "# dup\n\n## Requirements\n\n### Requirement: Token rotation\nFirst.\n\n```md\n### Requirement: Token rotation\n```\n\n~~~md\n### Requirement: Token   rotation\n~~~\n",
			dupTest: "# @spec-ref: " + dupSpec + "#Token rotation\n",
		})
		r := check(t, dir, spectrace.Options{CoverageMode: spectrace.CoverageAll})
		wantFindings(t, r, nil)
	})
}

func TestCheckSurfacesScannerErrors(t *testing.T) {
	const specPath = "openspec/specs/app/big/spec.md"
	const testPath = "tests/test_big.py"
	const validSpec = "# big\n\n## Requirements\n\n### Requirement: Small\nSmall.\n"
	const over4MiB = 4*1024*1024 + 16
	const over16MiB = 16*1024*1024 + 16

	t.Run("test file line exceeding 4 MiB scanner cap", func(t *testing.T) {
		dir := t.TempDir()
		writeRepo(t, dir, map[string]string{
			specPath: validSpec,
			testPath: "# " + strings.Repeat("x", over4MiB) + "\n",
		})
		r, err := spectrace.Check(spectrace.Options{
			FS:           os.DirFS(dir),
			TestGlobs:    []string{"tests/**/test_*.py"},
			CoverageMode: spectrace.CoverageAll,
		})
		if !errors.Is(err, bufio.ErrTooLong) || r.ExitCode != spectrace.ExitError {
			t.Fatalf("got (exit=%d, err=%v), want (exit=%d, ErrTooLong)", r.ExitCode, err, spectrace.ExitError)
		}
	})

	t.Run("spec file line exceeding 4 MiB scanner cap", func(t *testing.T) {
		dir := t.TempDir()
		writeRepo(t, dir, map[string]string{
			specPath: validSpec + strings.Repeat("a", over4MiB) + "\n",
			testPath: "# @spec-ref: " + specPath + "#Small\n",
		})
		r, err := spectrace.Check(spectrace.Options{
			FS:           os.DirFS(dir),
			TestGlobs:    []string{"tests/**/test_*.py"},
			CoverageMode: spectrace.CoverageAll,
		})
		if !errors.Is(err, bufio.ErrTooLong) || r.ExitCode != spectrace.ExitError {
			t.Fatalf("got (exit=%d, err=%v), want (exit=%d, ErrTooLong)", r.ExitCode, err, spectrace.ExitError)
		}
	})

	t.Run("git diff line exceeding 16 MiB scanner cap", func(t *testing.T) {
		dir := t.TempDir()
		writeRepo(t, dir, map[string]string{
			specPath: validSpec,
			testPath: "# @spec-ref: " + specPath + "#Small\n",
		})
		hugeDiff := []byte("diff --git a/" + specPath + " b/" + specPath + "\n" +
			"--- a/" + specPath + "\n" +
			"+++ b/" + specPath + "\n" +
			"@@ -1,1 +1,1 @@\n+" + strings.Repeat("z", over16MiB) + "\n")
		fakeGit := func(args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "merge-base" {
				return []byte("deadbeef\n"), nil
			}
			if len(args) > 1 && args[0] == "diff" && args[1] == "--name-only" {
				return []byte(specPath + "\n"), nil
			}
			if len(args) > 1 && args[0] == "diff" && args[1] == "-U0" {
				return hugeDiff, nil
			}
			return nil, nil
		}
		r, err := spectrace.Check(spectrace.Options{
			FS:           os.DirFS(dir),
			Git:          fakeGit,
			TestGlobs:    []string{"tests/**/test_*.py"},
			DiffBase:     "origin/main",
			CoverageMode: spectrace.CoverageDiff,
		})
		if !errors.Is(err, bufio.ErrTooLong) || r.ExitCode != spectrace.ExitError {
			t.Fatalf("got (exit=%d, err=%v), want (exit=%d, ErrTooLong)", r.ExitCode, err, spectrace.ExitError)
		}
	})
}
