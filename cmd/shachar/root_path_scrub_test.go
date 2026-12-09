package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// forgedRepo makes a repository root whose directory name carries a newline,
// a tab and a bidi override: the repo root is found by walking up from the
// working directory, so a clone directory's name is attacker-influencable.
func forgedRepo(t *testing.T) string {
	t.Helper()
	repo, _ := verifyEnv(t)
	forged := filepath.Join(repo, "clone\nscope: forged\tline\u202e")
	if err := os.Mkdir(forged, 0o755); err != nil {
		t.Fatal(err)
	}
	return forged
}

// assertNoForgedRootLines fails when a root path reached the text output with
// its newline, tab or bidi control intact.
func assertNoForgedRootLines(t *testing.T, label, out string) {
	t.Helper()
	if n := startsWithCount(out, "scope:"); n != 1 {
		t.Errorf("%s: %d lines start with scope:, want 1: %q", label, n, out)
	}
	if strings.ContainsAny(out, "\t\u202e") {
		t.Errorf("%s: tab or bidi control leaked: %q", label, out)
	}
}

func TestRootPathsInTextOutputCannotForgeLines(t *testing.T) {
	repo := forgedRepo(t)
	// update before init (the never-installed note), init (write path), init
	// (no-op path), verify and update — repo scope.
	for _, argv := range [][]string{
		{"--repo", repo, "update", "--assets-only"},
		{"--repo", repo, "init", "--yes"},
		{"--repo", repo, "init", "--yes"},
		{"--repo", repo, "verify"},
		{"--repo", repo, "update", "--assets-only"},
	} {
		_, out, errs := runCapture(t, argv...)
		assertNoForgedRootLines(t, strings.Join(argv[2:], " "), out)
		if strings.ContainsAny(errs, "\t\u202e") {
			t.Errorf("%v: stderr leaked a control: %q", argv[2:], errs)
		}
	}
	// User scope: the shadow notes carry the repo-local path.
	for _, argv := range [][]string{
		{"--repo", repo, "init", "--user", "--yes"},
		{"--repo", repo, "init", "--user", "--yes"},
		{"--repo", repo, "verify", "--user"},
	} {
		_, out, _ := runCapture(t, argv...)
		if !strings.Contains(out, "is shadowed by the repo-local copy at") {
			t.Fatalf("%v: no shadow note to check: %q", argv[2:], out)
		}
		assertNoForgedRootLines(t, strings.Join(argv[2:], " "), out)
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "scope: forged") {
				t.Errorf("%v: forged line: %q", argv[2:], l)
			}
		}
	}
}

func TestRootPathsStayExactInJSON(t *testing.T) {
	repo := forgedRepo(t)
	_, d, _ := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if d.Root != repo {
		t.Errorf("JSON root = %q, want %q", d.Root, repo)
	}
	if _, v := runVerifyJSON(t, repo, false); v.Root != repo {
		t.Errorf("verify JSON root = %q, want %q", v.Root, repo)
	}
}

func TestInitConfirmHeaderScrubsTheRoot(t *testing.T) {
	repo := forgedRepo(t)
	initSeams(t, true, strings.NewReader("n\n"))
	code, _, errs := runCapture(t, "--repo", repo, "init")
	if code != exitUsage || !strings.Contains(errs, "aborted") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if strings.ContainsAny(errs, "\t\u202e") || strings.Contains(errs, "\nscope: forged") {
		t.Errorf("confirm prompt leaked a root control: %q", errs)
	}
}
