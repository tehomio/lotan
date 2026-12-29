package worktreesweep

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// Why real git: whether a directory may go is git's own answer
// (check-ignore and ls-files), so the fixtures are real repositories.

var testArtifactDirs = []string{"target", "node_modules", "dist", "build"}

// artifactTree adds a linked worktree on a branch whose .gitignore ignores
// target/, node_modules/ and dist/ (but not build/), with nested artifact
// dirs, a gitignored dist/ holding a force-added tracked file, and a
// non-ignored build/ holding an ignored node_modules/.
func artifactTree(t *testing.T, f inventoryFixture, slug string) string {
	t.Helper()
	tree := filepath.Join(f.root, "lotan-"+slug)
	git(t, f.repo, "worktree", "add", "-q", "-b", "sched/"+slug, tree, f.base)
	writeFile(t, filepath.Join(tree, ".gitignore"), ".worktrees/\ntarget/\nnode_modules/\ndist/\n")
	writeFile(t, filepath.Join(tree, "rust", "src", "main.rs"), "fn main() {}\n")
	writeFile(t, filepath.Join(tree, "dist", "keep.txt"), "tracked\n")
	writeFile(t, filepath.Join(tree, "build", "keep.txt"), "tracked\n")
	git(t, tree, "add", ".gitignore", "rust/src/main.rs", "build/keep.txt")
	git(t, tree, "add", "-f", "dist/keep.txt")
	git(t, tree, "commit", "-q", "-m", "layout")

	writeFile(t, filepath.Join(tree, "rust", "target", "debug", "app"), "0123456789")
	writeFile(t, filepath.Join(tree, "web", "node_modules", "pkg", "index.js"), "abc")
	writeFile(t, filepath.Join(tree, "build", "node_modules", "dep.js"), "abcd")
	writeFile(t, filepath.Join(tree, "dist", "bundle.js"), "bundle")
	writeFile(t, filepath.Join(tree, "notes.txt"), "untracked\n")
	// A read-only directory, as Go's module cache leaves them.
	readOnly := filepath.Join(tree, "rust", "target", "debug", "ro")
	writeFile(t, filepath.Join(readOnly, "f"), "x")
	if err := os.Chmod(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o755) })
	return tree
}

func strippedPaths(res ArtifactStripResult) []string {
	var paths []string
	for _, s := range res.Stripped {
		paths = append(paths, s.Path)
	}
	slices.Sort(paths)
	return paths
}

func wantPresent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s should remain: %v", p, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Recursive stripping of gitignored worktree build artifacts
func TestStripWorktreeArtifactsRemovesOnlyIgnoredUntrackedDirs(t *testing.T) {
	f := newInventoryFixture(t)
	tree := artifactTree(t, f, "strip")
	outside := filepath.Join(f.root, "outside-target")
	writeFile(t, filepath.Join(outside, "precious"), "x")
	if err := os.Symlink(outside, filepath.Join(tree, "web", "target")); err != nil {
		t.Fatal(err)
	}

	res := StripWorktreeArtifacts(ArtifactStripOptions{Tree: tree, RepoRoot: f.repo, ArtifactDirs: testArtifactDirs})
	if res.Err != nil || len(res.Errors) != 0 {
		t.Fatalf("strip: err=%v errors=%v", res.Err, res.Errors)
	}
	want := []string{
		filepath.Join(tree, "build", "node_modules"),
		filepath.Join(tree, "rust", "target"),
		filepath.Join(tree, "web", "node_modules"),
	}
	if got := strippedPaths(res); !slices.Equal(got, want) {
		t.Errorf("stripped %v, want %v", got, want)
	}
	if res.Bytes != 10+1+3+4 {
		t.Errorf("Bytes = %d, want 18", res.Bytes)
	}
	for _, p := range want {
		if !absent(p) {
			t.Errorf("%s still present", p)
		}
	}
	wantPresent(t,
		filepath.Join(tree, "rust", "src", "main.rs"),
		filepath.Join(tree, "build", "keep.txt"),
		filepath.Join(tree, "dist", "keep.txt"),
		filepath.Join(tree, "dist", "bundle.js"),
		filepath.Join(tree, "notes.txt"),
		filepath.Join(tree, "web", "target"),
		filepath.Join(outside, "precious"),
	)
}

func TestStripWorktreeArtifactsDryRunRemovesNothing(t *testing.T) {
	f := newInventoryFixture(t)
	tree := artifactTree(t, f, "dry")
	res := StripWorktreeArtifacts(ArtifactStripOptions{Tree: tree, RepoRoot: f.repo, ArtifactDirs: testArtifactDirs, DryRun: true})
	if res.Err != nil || len(res.Stripped) != 3 || res.Bytes != 18 {
		t.Fatalf("dry run: %+v", res)
	}
	wantPresent(t, filepath.Join(tree, "rust", "target", "debug", "app"), filepath.Join(tree, "web", "node_modules"))
}

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Recursive stripping of gitignored worktree build artifacts
func TestStripWorktreeArtifactsRefusesThePrimaryCheckoutAndSymlinkRoots(t *testing.T) {
	f := newInventoryFixture(t)
	writeFile(t, filepath.Join(f.repo, "target", "x"), "x")
	plain := filepath.Join(f.root, "plain") // an existing directory with no .git file
	writeFile(t, filepath.Join(plain, "target", "x"), "x")
	tree := artifactTree(t, f, "link")
	link := filepath.Join(f.root, "link-to-tree")
	if err := os.Symlink(tree, link); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]ArtifactStripOptions{
		"primary":        {Tree: f.repo, RepoRoot: f.repo},
		"primary unset":  {Tree: f.repo},
		"symlink root":   {Tree: link, RepoRoot: f.repo},
		"relative":       {Tree: "lotan-link", RepoRoot: f.repo},
		"missing":        {Tree: filepath.Join(f.root, "gone"), RepoRoot: f.repo},
		"not a worktree": {Tree: plain, RepoRoot: f.repo},
	} {
		t.Run(name, func(t *testing.T) {
			opts.ArtifactDirs = testArtifactDirs
			if res := StripWorktreeArtifacts(opts); res.Err == nil || len(res.Stripped) != 0 {
				t.Fatalf("want a refusal, got %+v", res)
			}
		})
	}
	wantPresent(t, filepath.Join(f.repo, "target", "x"), filepath.Join(tree, "rust", "target"), filepath.Join(plain, "target", "x"))
}

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Recursive stripping of gitignored worktree build artifacts
func TestEligibleArtifactWorktrees(t *testing.T) {
	f := newSweepFixture(t)
	f.cfg.Worktree.StripArtifactsEnabled = true
	f.cfg.Worktree.ArtifactDirs = testArtifactDirs

	archived := f.tree(t, "archived", "tevel-archived", "main", true)
	f.closeBead("tevel-archived", day)
	active := filepath.Join(f.root, "lotan-active")
	git(t, f.repo, "worktree", "add", "-q", "-b", "sched/active", active, f.base)
	f.liveRun(t, "run-active", "tevel-active", active, "sched/active")
	parked := filepath.Join(f.root, "lotan-parked")
	git(t, f.repo, "worktree", "add", "-q", "-b", "sched/parked", parked, f.base)
	f.liveRun(t, "run-parked", "tevel-parked", parked, "sched/parked")
	for _, ev := range []string{events.RunLost, events.RunExhausted} {
		if _, err := f.st.Record("run-parked", ev, map[string]any{"reason": "fixture"}, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
	}
	busy := f.tree(t, "busy", "tevel-busy", "main", true)
	addProc(t, f.proc, "4242", filepath.Join(busy, "sub"), statusFor("S", os.Getuid(), os.Getuid()))
	manual := filepath.Join(f.root, "lotan-manual") // no run record: someone else's
	git(t, f.repo, "worktree", "add", "-q", "-b", "manual", manual, f.base)

	got, err := EligibleArtifactWorktrees(&f.cfg, f.st, f.runner, f.proc)
	if err != nil {
		t.Fatal(err)
	}
	why := map[string]string{}
	for _, w := range got {
		why[w.Path] = w.Why
	}
	want := map[string]string{archived: "no live run", parked: "parked"}
	if len(why) != len(want) || why[archived] != want[archived] || why[parked] != want[parked] {
		t.Errorf("eligible = %v, want %v", why, want)
	}

	f.cfg.Worktree.StripArtifactsEnabled = false
	if got, err := EligibleArtifactWorktrees(&f.cfg, f.st, f.runner, f.proc); err != nil || len(got) != 0 {
		t.Errorf("disabled: %v, %v", got, err)
	}
	f.cfg.Worktree.StripArtifactsEnabled = true
	// A process probe that fails lists nothing.
	addProc(t, f.proc, "77", "", statusFor("S", os.Getuid(), os.Getuid()))
	if got, err := EligibleArtifactWorktrees(&f.cfg, f.st, f.runner, f.proc); err == nil || len(got) != 0 {
		t.Errorf("failed probe: %v, %v", got, err)
	}
}
