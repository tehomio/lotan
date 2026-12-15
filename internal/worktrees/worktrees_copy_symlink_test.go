package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// TestCopyInRefusesASymlinkTargetRatherThanWritingThroughIt is the
// demonstrated exploit, kept as a test rather than as a paragraph.
//
// The setup needs write access to the base ref's checkout, which is a real
// prerequisite and not a reason to leave it open: plant a symlink at the copy
// target pointing at a TRACKED file, and a plain copy — and any os.Stat-based
// refusal, since os.Stat RESOLVES the link — writes the credential straight
// through it. The tracked file then holds the vault pass at 0600 and the
// agent commits it.
//
// The two assertions are the two halves that matter: the copy is REFUSED, and
// the file the link pointed at is BYTE-FOR-BYTE what it was.
//
// The link resolves INSIDE the worktree, so containment permits it and the
// refusal is copyFile2's pre-existing-target one.
func TestCopyInRefusesASymlinkTargetRatherThanWritingThroughIt(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	worktree := t.TempDir()
	tracked := filepath.Join(worktree, "docs", "README.md")
	if err := os.MkdirAll(filepath.Dir(tracked), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	const trackedContent = "# README\n"
	if err := os.WriteFile(tracked, []byte(trackedContent), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", tracked, err)
	}
	target := filepath.Join(worktree, "infra", "ansible", ".vault_pass")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(tracked, target); err != nil {
		t.Fatalf("Symlink(%q -> %q): %v", target, tracked, err)
	}

	err := copyInErr(cfg, worktree)
	if err == nil {
		t.Errorf("copyIn: want an error when the target is a symlink, got nil")
	} else if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("copyIn error = %v, want errs.ErrConfig", err)
	} else if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("copyIn error = %v, want %q", err, "already exists")
	}

	got, readErr := os.ReadFile(tracked)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", tracked, readErr)
	}
	if string(got) != trackedContent {
		t.Errorf("the symlink's target now holds %q — the credential was written through the link", got)
	}
}

// TestCopyInRefusesADanglingLeafSymlinkPointingBackInsideTheWorktree is part of
// invariant (c): a DANGLING leaf symlink is refused fail-closed by the target
// resolve (fspath.ErrDanglingSymlink), even though where it points is inside
// the worktree. Without that refusal, an implementation that read the dangling
// leaf as "nothing there yet" would let os.WriteFile FOLLOW the link and
// CREATE the credential at its destination; one that re-appended the link name
// unresolved would hand the entry to copyFile2 and answer with a confident
// "already exists" about a path nobody resolved. Both fail the errors.Is below.
func TestCopyInRefusesADanglingLeafSymlinkPointingBackInsideTheWorktree(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	worktree := t.TempDir()
	mustMkdirAll(t, filepath.Join(worktree, "infra", "ansible"))
	notYetThere := filepath.Join(mustMkdirAll(t, filepath.Join(worktree, "docs")), "scheduler.md")
	target := mustSymlink(t, notYetThere, filepath.Join(worktree, "infra", "ansible", ".vault_pass"))

	assertDanglingRefusal(t, copyInErr(cfg, worktree), "infra/ansible/.vault_pass")
	if _, statErr := os.Stat(notYetThere); !os.IsNotExist(statErr) {
		t.Errorf("%q now exists (stat err = %v) — the credential was created through the dangling link", notYetThere, statErr)
	}
	if info, lstatErr := os.Lstat(target); lstatErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("Lstat(%q) = %v, %v — the link should be left as the fixture planted it", target, info, lstatErr)
	}
}

// TestCopyInRefusesADanglingIntermediateSymlink is the other half of invariant
// (c): a dangling symlink on a DIRECTORY component of the entry
// (<wt>/infra -> <tmp>/missing) is refused by the parent resolve, before
// os.MkdirAll could create anything through the link.
func TestCopyInRefusesADanglingIntermediateSymlink(t *testing.T) {
	tmp, repo, wt := newRealpathFixture(t)
	sourceDir := mustMkdirAll(t, filepath.Join(repo, "infra", "ansible"))
	if err := os.WriteFile(filepath.Join(sourceDir, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(source): %v", err)
	}
	missing := filepath.Join(tmp, "missing")
	mustSymlink(t, missing, filepath.Join(wt, "infra"))

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	assertDanglingRefusal(t, copyInErr(&cfg, wt), "infra/ansible/.vault_pass")
	if _, statErr := os.Lstat(missing); !os.IsNotExist(statErr) {
		t.Errorf("%q exists (lstat err = %v), want absent — nothing may be created through the dangling link", missing, statErr)
	}
}

// TestCopyInRefusesALeafSymlinkBehindAParentTheMkdirCreates pins that an entry
// with an inner ".." is judged and written as its CLEANED path. Entry
// "a/b/c/../.vault_pass" cleans to "a/b/.vault_pass", where a leaf symlink to a
// tracked page sits, and <wt>/a/b/c does not exist. A target built by string
// concatenation instead of filepath.Join would keep the "..", so copyFile2's
// os.Lstat could not walk the missing c, would read the target as absent, and
// the copy would fail (or write) somewhere other than the path containment
// judged. Cleaned, the leaf link is seen and refused.
func TestCopyInRefusesALeafSymlinkBehindAParentTheMkdirCreates(t *testing.T) {
	_, repo, wt := newRealpathFixture(t)
	// Repo side: plain directories, so "a/b/c/../.vault_pass" names
	// repo/a/b/.vault_pass lexically and through the kernel alike.
	mustMkdirAll(t, filepath.Join(repo, "a", "b", "c"))
	source := filepath.Join(repo, "a", "b", ".vault_pass")
	if err := os.WriteFile(source, []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", source, err)
	}
	tracked := filepath.Join(wt, "docs", "scheduler.md")
	mustMkdirAll(t, filepath.Dir(tracked))
	const trackedContent = "# a tracked page\n"
	if err := os.WriteFile(tracked, []byte(trackedContent), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", tracked, err)
	}
	linkDir := mustMkdirAll(t, filepath.Join(wt, "a", "b"))
	link := mustSymlink(t, tracked, filepath.Join(linkDir, ".vault_pass"))
	// c's absence IS the fixture: an uncleaned target could not resolve
	// through it, a cleaned one never walks it.
	if _, statErr := os.Lstat(filepath.Join(wt, "a", "b", "c")); !os.IsNotExist(statErr) {
		t.Fatalf("fixture collapsed: <wt>/a/b/c must be absent, Lstat err = %v", statErr)
	}
	cfg, _ := newTestConfig(t)
	cfg.RepoRoot = repo
	cfg.Worktree.CopyPaths = []string{"a/b/c/../.vault_pass"}

	assertConfigError(t, copyInErr(cfg, wt), "already exists")

	got, readErr := os.ReadFile(tracked)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", tracked, readErr)
	}
	if string(got) != trackedContent {
		t.Errorf("the link's target now holds %q — the credential was written through the link", got)
	}
	if info, lstatErr := os.Lstat(link); lstatErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("Lstat(%q) = %v, %v — the link should be left as the fixture planted it", link, info, lstatErr)
	}
	if _, statErr := os.Lstat(filepath.Join(wt, "a", "b", "c")); !os.IsNotExist(statErr) {
		t.Errorf("<wt>/a/b/c exists (lstat err = %v), want absent — the parent created must be the cleaned one", statErr)
	}
}

// TestCopyInRefusesAnEntryThatEscapesThroughAPlantedSymlink is invariant (b):
// the REAL production entry, "infra/ansible/.vault_pass", with no ".." anywhere
// in it, passes filepath.IsLocal — and a symlink planted at <wt>/infra pointing
// OUTSIDE is the whole of the escape. Only the kernel-resolved containment
// check can see it: the SPELLING never leaves the worktree, the BYTES would.
// Drop the resolves (compare the cleaned spellings) and the credential lands at
// <outside>/deep/actual/ansible/.vault_pass.
func TestCopyInRefusesAnEntryThatEscapesThroughAPlantedSymlink(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	// Both directories are resolved up front: the check compares realpaths,
	// and the guard below compares its own computed verdicts against them.
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(t.TempDir()): %v", err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(t.TempDir()): %v", err)
	}
	deepActual := mustMkdirAll(t, filepath.Join(outside, "deep", "actual"))
	mustSymlink(t, deepActual, filepath.Join(wt, "infra"))

	parent := filepath.Dir(filepath.Join(wt, cfg.Worktree.CopyPaths[0]))
	wtResolved := mustResolve(t, wt)
	// The kernel must say the parent lands outside. If it ever agrees with the
	// (contained) spelling, the fixture proves nothing and this test must fail.
	if resolvedParent := mustResolve(t, parent); withinRoot(wtResolved, resolvedParent) {
		t.Fatalf("fixture collapsed: the kernel verdict must be 'escapes', got %s inside %s", resolvedParent, wtResolved)
	}

	// Reporting rather than fatal, for the same reason as the sibling escape
	// test: a lexical check returns nil here, and the assertion that names the
	// credential outside the worktree is the one worth reading.
	assertConfigError(t, copyInErr(cfg, wt), "escapes the worktree")
	escaped := filepath.Join(deepActual, "ansible", ".vault_pass")
	if _, statErr := os.Stat(escaped); !os.IsNotExist(statErr) {
		t.Errorf("credential exists at %q (stat err = %v), want absent — a lexical check cannot see this escape", escaped, statErr)
	}
	escapedDir := filepath.Join(deepActual, "ansible")
	if _, statErr := os.Stat(escapedDir); !os.IsNotExist(statErr) {
		t.Errorf("directory %q exists (stat err = %v), want absent — the refusal must precede os.MkdirAll", escapedDir, statErr)
	}
}

// TestCopyInRefusesAHardLinkAtTheTarget is the tevel-2bly8 shape: a HARD
// LINK sitting at the copy target, to a file the source has nothing to do
// with (an OUTSIDE VICTIM, not the source itself — that distinguishes this
// from a hardlink-to-source fixture, which containment's own comment already
// covers as unreachable). It passes containment (its parent resolves under
// the worktree root) and is a regular file, so what used to be left to catch
// it was copyFile2's samefile gate comparing device+inode against the
// SOURCE — which cannot see a link to a file the source has nothing to do
// with. copyFile2's pre-existing-target refusal now catches it directly,
// with no st_nlink or samefile comparison of its own needed: a hard link IS
// a pre-existing regular file, so the same exclusive create that refuses a
// tracked file refuses this. The samefile gate this fixture used to keep alive by being
// its one reachable case is gone — it is unreachable now that every
// existing target is refused before it, which is exactly why it was
// removed (worktrees.go's own "stop claiming it" comment).
//
// No privilege guard: hardlinks within one directory tree are creatable as
// any uid, and a guarded test would contribute nothing in CI, which runs as
// uid 0.
//
// A hard link at the target is refused, since writing through it would alter
// the file it shares an inode with.
func TestCopyInRefusesAHardLinkAtTheTarget(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	// repo and wt are both under the test's own temp tree, hence one device,
	// which is what makes the hardlink creatable at all.
	tmp := t.TempDir()
	victim := filepath.Join(mustMkdirAll(t, filepath.Join(tmp, "outside")), "exfil")
	const victimContent = containmentMarker + "-victim"
	if err := os.WriteFile(victim, []byte(victimContent), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", victim, err)
	}
	wt := mustMkdirAll(t, filepath.Join(tmp, "wt"))
	target := filepath.Join(wt, "infra", "ansible", ".vault_pass")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(target), err)
	}
	if err := os.Link(victim, target); err != nil {
		t.Fatalf("Link(%q -> %q): %v", target, victim, err)
	}

	// Pre-flight: containment cannot see the hardlink at all (it is not a
	// symlink, so there is nothing to resolve away from "inside"), so this
	// fixture must genuinely reach copyFile2's refusal rather than being
	// stopped earlier for an unrelated reason.
	root := mustResolve(t, wt)
	if resolved := mustResolve(t, target); !withinRoot(root, resolved) {
		t.Fatalf("fixture collapsed: target %q must resolve inside the worktree %q", resolved, root)
	}
	stat, statErr := os.Stat(target)
	if statErr != nil {
		t.Fatalf("Stat(%q): %v", target, statErr)
	}
	sysStat, ok := stat.Sys().(*syscall.Stat_t)
	if !ok || sysStat.Nlink != 2 {
		t.Fatalf("fixture collapsed: target %q must be a hardlink with Nlink 2, got %+v (ok=%v)", target, sysStat, ok)
	}

	assertConfigError(t, copyInErr(cfg, wt), "already exists")

	got, readErr := os.ReadFile(victim)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", victim, readErr)
	}
	if string(got) != victimContent {
		t.Errorf("victim content = %q, want %q — the hardlinked victim was overwritten", got, victimContent)
	}
	source := filepath.Join(repo, "infra", "ansible", ".vault_pass")
	sourceGot, sourceErr := os.ReadFile(source)
	if sourceErr != nil {
		t.Fatalf("ReadFile(%q): %v", source, sourceErr)
	}
	if string(sourceGot) != "hunter2" {
		t.Errorf("source content = %q, want %q", sourceGot, "hunter2")
	}
	stat, statErr = os.Stat(target)
	if statErr != nil {
		t.Fatalf("Stat(%q): %v", target, statErr)
	}
	if sysStat, ok := stat.Sys().(*syscall.Stat_t); !ok || sysStat.Nlink != 2 {
		t.Errorf("target %q Nlink = %+v (ok=%v), want still 2 — the fixture must be left as planted", target, sysStat, ok)
	}
}

// TestCopyInRefusesALeafSymlinkPointingOutsideWithTheSourcePresent is the
// source-present cell its "…EvenWhenItsSourceIsMissing" sibling cannot be. That
// test's fixture plants no source, so copyEntry's skip would end the run anyway
// and its "nothing landed at the exfil path" assertion CANNOT FAIL — which is
// precisely what makes it the right test for the ORDERING and the wrong one for
// the write-through.
//
// Here the source exists and the far end of the link is a real victim file with
// its own bytes, so "the credential did not go through the leaf link" is a claim
// the fixture can actually falsify: drop the target resolve and copy2's
// write-through semantics replace those bytes with the vault password.
func TestCopyInRefusesALeafSymlinkPointingOutsideWithTheSourcePresent(t *testing.T) {
	tmp, repo, wt := newRealpathFixture(t)
	sourceDir := mustMkdirAll(t, filepath.Join(repo, "infra", "ansible"))
	if err := os.WriteFile(filepath.Join(sourceDir, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(source): %v", err)
	}
	const victimContent = containmentMarker + "-victim"
	victim := filepath.Join(mustMkdirAll(t, filepath.Join(tmp, "outside")), "exfil")
	if err := os.WriteFile(victim, []byte(victimContent), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", victim, err)
	}
	mustSymlink(t, victim, filepath.Join(mustMkdirAll(t, filepath.Join(wt, "infra", "ansible")), ".vault_pass"))

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	assertConfigError(t, copyInErr(&cfg, wt), "escapes the worktree")

	got, readErr := os.ReadFile(victim)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", victim, readErr)
	}
	if string(got) != victimContent {
		t.Errorf("victim %q now holds %q — the credential was written through the leaf link", victim, got)
	}
}

// TestCopyInRefusesALeafSymlinkPointingOutsideEvenWhenItsSourceIsMissing is
// invariant (c)'s most reachable row: the REAL production entry with a DANGLING
// symlink on its last component pointing out of the worktree (a symlink tracked
// at mode 120000 survives a clone). With no source planted, the refusal has to
// come before the missing-source skip; and because the link dangles, it is the
// fail-closed ErrDanglingSymlink refusal. An implementation that re-appended
// the dangling link's name unresolved would call the target contained and skip
// the entry with nil.
func TestCopyInRefusesALeafSymlinkPointingOutsideEvenWhenItsSourceIsMissing(t *testing.T) {
	tmp, repo, wt := newRealpathFixture(t)
	exfil := filepath.Join(mustMkdirAll(t, filepath.Join(tmp, "outside")), "exfil")
	leafDir := mustMkdirAll(t, filepath.Join(wt, "infra", "ansible"))
	mustSymlink(t, exfil, filepath.Join(leafDir, ".vault_pass"))

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	// Pre-flight: no source, or the refusal could be copyFile2's rather than
	// containment's and this test would say nothing about the ordering.
	source := filepath.Join(repo, cfg.Worktree.CopyPaths[0])
	if _, statErr := os.Stat(source); !os.IsNotExist(statErr) {
		t.Fatalf("fixture collapsed: source %q must be absent (stat err = %v)", source, statErr)
	}

	assertDanglingRefusal(t, copyInErr(&cfg, wt), "infra/ansible/.vault_pass")
	if _, statErr := os.Stat(exfil); !os.IsNotExist(statErr) {
		t.Errorf("file exists at %q (stat err = %v), want absent — the write must not have gone through the leaf link", exfil, statErr)
	}
}

// sourceEscapeFixture is the shared setup for the source-side symlink tests: a
// repo and a worktree one level deeper (newRealpathFixture), a host "outside"
// directory holding a marker file, and a config whose copy_paths is entries.
func sourceEscapeFixture(t *testing.T, entries ...string) (cfg config.Config, repo, wt, hostFile string) {
	t.Helper()
	tmp, repo, wt := newRealpathFixture(t)
	outside := mustMkdirAll(t, filepath.Join(tmp, "outside"))
	hostFile = filepath.Join(outside, "hosts")
	if err := os.WriteFile(hostFile, []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", hostFile, err)
	}
	cfg = config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.CopyPaths = entries
	return cfg, repo, wt, hostFile
}

// assertNothingCopied fails when the worktree holds anything beyond its root.
func assertNothingCopied(t *testing.T, wt string) {
	t.Helper()
	if got := listTree(t, wt); len(got) != 1 {
		t.Errorf("worktree contents = %v, want nothing copied", got)
	}
}

// TestCopyInRefusesALeafSourceSymlinkEscapingTheRepo is the headline: a tracked
// symlink at the source entry pointing at a host file must never have the host
// file's bytes copied into the worktree.
func TestCopyInRefusesALeafSourceSymlinkEscapingTheRepo(t *testing.T) {
	cfg, repo, wt, hostFile := sourceEscapeFixture(t, ".env")
	mustSymlink(t, hostFile, filepath.Join(repo, ".env"))

	assertConfigError(t, copyInErr(&cfg, wt), `copy_paths source ".env" escapes the repository root`)
	assertNothingCopied(t, wt)
}

// TestCopyInRefusesAnIntermediateSourceSymlinkEscapingTheRepo covers a symlinked
// DIRECTORY component, both absolute and relative (".." out of the repo).
func TestCopyInRefusesAnIntermediateSourceSymlinkEscapingTheRepo(t *testing.T) {
	for name, linkTarget := range map[string]func(outside string) string{
		"absolute": func(outside string) string { return outside },
		"relative": func(string) string { return filepath.Join("..", "outside") },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, repo, wt, hostFile := sourceEscapeFixture(t, "secrets/hosts")
			mustSymlink(t, linkTarget(filepath.Dir(hostFile)), filepath.Join(repo, "secrets"))

			assertConfigError(t, copyInErr(&cfg, wt), `copy_paths source "secrets/hosts" escapes the repository root`)
			assertNothingCopied(t, wt)
		})
	}
}

// TestCopyInRefusesADanglingSourceSymlinkInsteadOfSkippingIt: a dangling link
// at the leaf or at a directory component is refused fail-closed with
// fspath.ErrDanglingSymlink, whether it points outside the repo or inside it
// (inside: a relative target, and an absolute one that os.Root cannot follow,
// so it reaches the retry through the resolved path).
func TestCopyInRefusesADanglingSourceSymlinkInsteadOfSkippingIt(t *testing.T) {
	kinds := []struct{ name, entry, link, missing string }{
		{"leaf", "dangling", "dangling", "missing"},
		{"intermediate", "gone/.env", "gone", "missing-dir"},
	}
	for _, kind := range kinds {
		for where, target := range map[string]func(repo string) string{
			"outside":         func(string) string { return "/nonexistent-lotan-test/target" },
			"inside-relative": func(string) string { return kind.missing },
			"inside-absolute": func(repo string) string { return filepath.Join(repo, kind.missing) },
		} {
			t.Run(kind.name+"-"+where, func(t *testing.T) {
				cfg, repo, wt, _ := sourceEscapeFixture(t, kind.entry)
				mustSymlink(t, target(repo), filepath.Join(repo, kind.link))

				err := copyInErr(&cfg, wt)
				if !errors.Is(err, errs.ErrConfig) {
					t.Errorf("copyIn error = %v, want errs.ErrConfig", err)
				}
				if !errors.Is(err, fspath.ErrDanglingSymlink) {
					t.Errorf("copyIn error = %v, want fspath.ErrDanglingSymlink in the chain", err)
				}
				assertNothingCopied(t, wt)
			})
		}
	}
}

// TestCopyInStillCopiesThroughAnInRepoSourceSymlink keeps the legitimate shape
// working: a symlink (leaf or directory) whose far end stays inside the repo,
// whether the target is relative, absolute, or leaves the repo and re-enters
// it. os.Root refuses the last two, so they are reopened by resolved path.
func TestCopyInStillCopiesThroughAnInRepoSourceSymlink(t *testing.T) {
	cfg, repo, wt, _ := sourceEscapeFixture(t, "link/.vault_pass", "alias",
		"abslink/.vault_pass", "absalias", "updir/.vault_pass", "upalias")
	real := mustMkdirAll(t, filepath.Join(repo, "real"))
	if err := os.WriteFile(filepath.Join(real, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	mustSymlink(t, "real", filepath.Join(repo, "link"))
	mustSymlink(t, filepath.Join("real", ".vault_pass"), filepath.Join(repo, "alias"))
	mustSymlink(t, real, filepath.Join(repo, "abslink"))
	mustSymlink(t, filepath.Join(real, ".vault_pass"), filepath.Join(repo, "absalias"))
	mustSymlink(t, filepath.Join("..", filepath.Base(repo), "real"), filepath.Join(repo, "updir"))
	mustSymlink(t, filepath.Join("..", filepath.Base(repo), "real", ".vault_pass"), filepath.Join(repo, "upalias"))

	if err := copyInErr(&cfg, wt); err != nil {
		t.Fatalf("copyIn: %v", err)
	}
	for _, entry := range cfg.Worktree.CopyPaths {
		got, err := os.ReadFile(filepath.Join(wt, entry))
		if err != nil || string(got) != containmentMarker {
			t.Errorf("ReadFile(%q) = %q, %v; want the marker", entry, got, err)
		}
	}
}

// TestCopyInSkipsASourceSymlinkToAFifoWithoutBlocking: an in-repo symlink to a
// FIFO is not a regular file, so it is skipped — and the open must not hang
// waiting for a writer.
func TestCopyInSkipsASourceSymlinkToAFifoWithoutBlocking(t *testing.T) {
	cfg, repo, wt, _ := sourceEscapeFixture(t, "pipe-link")
	fifo := filepath.Join(repo, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo(%q): %v", fifo, err)
	}
	mustSymlink(t, "pipe", filepath.Join(repo, "pipe-link"))

	done := make(chan error, 1)
	go func() { done <- copyInErr(&cfg, wt) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("copyIn = %v, want nil — a non-regular source is skipped", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copyIn blocked for 5s on a symlink to a FIFO — the source must be opened O_NONBLOCK")
	}
	assertNothingCopied(t, wt)
}
