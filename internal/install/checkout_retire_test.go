package install_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/install"
)

// RetireCheckoutInstall removes the untracked leftovers of a repo-scope
// install (untracked, ignored .lotan/ files, core formulas, marker-bearing
// .agents/ wrappers) only when no run is live, and never a tracked file or an
// untracked .lotan/ file Git does not ignore.
func TestRetireCheckoutInstallRemovesUntrackedLeftoversWhenIdle(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	marked := "---\nname: x\n---\n" + adapters.GeneratedMarker + "\n"
	tracked := []string{".lotan/skills/tracked.md", ".beads/formulas/lotan-tracked.formula.toml", ".agents/skills/tracked/SKILL.md"}
	for _, rel := range tracked {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(rel)), marked, 0o644)
	}
	git(t, repo, append([]string{"add"}, tracked...)...)
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "tracked")
	retirable := []string{
		".agents/skills/lotan-build/SKILL.md",
		".beads/formulas/lotan-build.formula.toml",
		".beads/formulas/mol-lotan-x.formula.toml",
		".lotan/scripts/y.py",
		".lotan/skills/x.md",
	}
	writeFile(t, filepath.Join(repo, ".gitignore"), "/.lotan/scripts/\n/.lotan/skills/\n", 0o644)
	kept := []string{".beads/formulas/other.formula.toml", ".agents/skills/own/SKILL.md", ".lotan/notes/mine.md"}
	for _, rel := range retirable {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(rel)), marked, 0o644)
	}
	for _, rel := range kept {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(rel)), "mine\n", 0o644)
	}
	_, roots := consumerRoots(t, repo)

	rep, err := install.RetireCheckoutInstall(roots, true)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Deferred || len(rep.Removed) != 0 || !slices.Equal(rep.Pending, retirable) {
		t.Fatalf("live retirement = %+v, want deferred with %v pending", rep, retirable)
	}
	for _, rel := range retirable {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("%s removed while a run is live: %v", rel, err)
		}
	}

	rep, err = install.RetireCheckoutInstall(roots, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deferred || !slices.Equal(rep.Removed, retirable) {
		t.Fatalf("idle retirement = %+v, want %v removed", rep, retirable)
	}
	for _, rel := range retirable {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("%s survived: %v", rel, err)
		}
	}
	for _, rel := range append(tracked, kept...) {
		if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s was removed: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "skills", "lotan-build")); !os.IsNotExist(err) {
		t.Errorf("the emptied wrapper directory stayed: %v", err)
	}

	// With nothing left to retire a live run defers nothing.
	if rep, err := install.RetireCheckoutInstall(roots, true); err != nil || rep.Deferred || len(rep.Pending) != 0 {
		t.Fatalf("live retirement of a clean checkout = %+v, %v; want nothing deferred", rep, err)
	}

	// The source checkout's roots are never examined.
	if rep, err := install.RetireCheckoutInstall(assetroots.Roots{RepoRoot: repo, CoreRoot: repo}, false); err != nil || rep.Checkout != "" {
		t.Fatalf("source roots = %+v, %v; want nothing examined", rep, err)
	}
}
