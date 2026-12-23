package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// makeSourceRepo turns dir into a Git repository that config.IsLotanSource
// recognizes as the tehomio/lotan source checkout.
func makeSourceRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"remote", "add", "origin", "https://github.com/tehomio/lotan.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	marker := filepath.Join(dir, "internal", "payload", "gen", "main.go")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRemovedScopeFlagsExit2BeforeAnyRead pins that --user and --stealth exit 2
// naming the plain command on init, update, verify, activate and tiers resolve.
func TestRemovedScopeFlagsExit2BeforeAnyRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"init --user", []string{"init", "--user", "--yes"}, "run lotan init"},
		{"init --stealth", []string{"init", "--stealth", "--yes"}, "run lotan init"},
		{"update --user", []string{"update", "--assets-only", "--user"}, "run lotan update"},
		{"update --stealth", []string{"update", "--stealth"}, "run lotan update"},
		{"verify --user", []string{"verify", "--user"}, "run lotan verify"},
		{"verify --stealth", []string{"verify", "--stealth"}, "run lotan verify"},
		{"activate --user", []string{"activate", "--user"}, "run lotan activate"},
		{"activate --stealth", []string{"activate", "--stealth"}, "run lotan activate"},
		{"tiers resolve --user", []string{"tiers", "resolve", "--user", "mid-engineer"}, "run lotan tiers resolve"},
		{"tiers resolve --stealth", []string{"tiers", "resolve", "--stealth", "mid-engineer"}, "run lotan tiers resolve"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errs := runCapture(t, tc.argv...)
			if code != exitUsage {
				t.Fatalf("exit = %d, want %d; stderr=%q", code, exitUsage, errs)
			}
			if !strings.Contains(errs, "--user/--stealth were removed") || !strings.Contains(errs, tc.want) {
				t.Fatalf("stderr = %q, want removed message naming %q", errs, tc.want)
			}
		})
	}
}

// installPayload writes the whole payload into target with plain MkdirAll/WriteFile: a fixture writer for
// verify/update tests, NOT init (init writes through install.Install, which refuses symlinked components).
func installPayload(t *testing.T, target install.Target) int {
	t.Helper()
	entries, err := install.ExpectedEntries(target)
	if err != nil || len(entries) == 0 {
		t.Fatalf("payload entries: %d, %v", len(entries), err)
	}
	for _, e := range entries {
		p := target.Path(e.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, e.Content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return len(entries)
}

func runCapture(t *testing.T, argv ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(argv, &out, &errb)
	return code, out.String(), errb.String()
}

// expectedFor is the entry set a scope should hold: the payload plus
// rendered adapters in the repo scope, and in the user scope the user Target
// of the test's HOME (the payload, harness agents and the user render).
func expectedFor(t *testing.T, user bool) ([]archive.Entry, error) {
	t.Helper()
	if !user {
		return install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	}
	target, err := install.Resolve(true, "")
	if err != nil {
		return nil, err
	}
	return install.ExpectedEntries(target)
}

func wantCounts(t *testing.T, got verifyCounts, matches, modified, missing, unexpected int) {
	t.Helper()
	want := verifyCounts{matches, modified, missing, unexpected}
	if got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}
