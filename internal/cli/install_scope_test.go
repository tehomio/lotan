package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// TestResolveInstallTargetsScopes pins that both targets come from one
// discovery: without --user target and repo are the same repo-local scope; with
// --user target is the user scope and repo is still that same repo-local scope.
func TestResolveInstallTargetsScopes(t *testing.T) {
	repo, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	r, rr, err := resolveInstallTargets(options{repo: repo}, false)
	if err != nil || r.Scope != install.ScopeRepo || rr != r {
		t.Fatalf("repo targets = %+v, %+v, %v", r, rr, err)
	}
	u, ur, err := resolveInstallTargets(options{repo: repo}, true)
	if err != nil || u.Scope != install.ScopeUser || u.Root == r.Root {
		t.Fatalf("user target = %+v, %v (repo %+v)", u, err, r)
	}
	if ur != r {
		t.Fatalf("--user repo target = %+v, want the repo-local %+v", ur, r)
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
