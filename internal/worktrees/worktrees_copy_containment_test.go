package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

// containmentMarker is the stand-in credential the containment escape fixture
// below plants. It is a MARKER and never a real secret: the assertions print
// file contents on failure, and a grep for this string is enough to prove
// nothing real was ever involved.
const containmentMarker = "MARKER-copy-paths-containment"

// TestCopyInRefusesAnEntryWhoseTargetEscapesTheWorktree is invariant (a)'s
// end-to-end row: entry "../victim/.vault_pass", no symlink planted anywhere,
// would file the Ansible vault password outside the worktree.
// config.Worktree.CopyPaths is an unvalidated []string straight off TOML, and
// .agents/scheduler.toml is a TRACKED file, so the escape is reachable by a pull
// request. filepath.IsLocal refuses it before anything is created.
//
// The fixture is newRealpathFixture's rather than newTestConfig's, for the
// reason its own comment gives: the worktree has to sit one level deeper than
// the repo, so the escaped target's parent (<tmp>/wt) is neither inside the
// worktree (<tmp>/wt/run) nor the source's directory (<tmp>/victim).
func TestCopyInRefusesAnEntryWhoseTargetEscapesTheWorktree(t *testing.T) {
	tmp, repo, wt := newRealpathFixture(t)
	victimDir := mustMkdirAll(t, filepath.Join(tmp, "victim"))
	// The source must EXIST and be regular, or copyIn would skip the entry
	// for that reason and the test would pass without exercising anything:
	// filepath.Join(repo, "../victim/.vault_pass") names this file.
	victimSource := filepath.Join(victimDir, ".vault_pass")
	if err := os.WriteFile(victimSource, []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", victimSource, err)
	}
	// os.WriteFile's mode argument is masked by the process umask on create,
	// so the mode is pinned explicitly rather than trusted from the call.
	if err := os.Chmod(victimSource, 0o600); err != nil {
		t.Fatalf("Chmod(%q): %v", victimSource, err)
	}

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.CopyPaths = []string{"../victim/.vault_pass"}

	// The refusal is asserted through assertConfigError, which reports rather
	// than fatals: the side-effect assertions below are the ones that name the
	// escaped credential, and they must still run when a mutant removes the
	// refusal and copyIn returns nil.
	assertConfigError(t, copyInErr(&cfg, wt), notLocalRefusal)

	// This is the assertion that fails loudly without any refusal: it is
	// where copyIn would file the credential.
	escaped := filepath.Join(tmp, "wt", "victim", ".vault_pass")
	if _, statErr := os.Stat(escaped); !os.IsNotExist(statErr) {
		t.Errorf("credential exists at %q (stat err = %v), want absent — it must not leave the worktree", escaped, statErr)
	}
	// And this is what pins the check AHEAD of os.MkdirAll: failing closed
	// means no side effect outside the worktree at all, not even an empty
	// directory.
	escapedDir := filepath.Join(tmp, "wt", "victim")
	if _, statErr := os.Stat(escapedDir); !os.IsNotExist(statErr) {
		t.Errorf("directory %q exists (stat err = %v), want absent — the refusal must precede os.MkdirAll", escapedDir, statErr)
	}
	got, readErr := os.ReadFile(victimSource)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", victimSource, readErr)
	}
	if string(got) != containmentMarker {
		t.Errorf("source content = %q, want %q — the refusal must not have touched it", got, containmentMarker)
	}
}

// TestCopyInRefusesAnEscapingEntryEvenWhenItsSourceIsMissing pins the
// ORDERING copyEntry's comment claims: the refusal precedes os.Stat(source),
// because it asks whether the CONFIG ENTRY is legal, not whether a source
// happens to exist today — an escaping entry must not be able to hide behind a
// missing one. Move the refusal below the source skip and this returns nil.
func TestCopyInRefusesAnEscapingEntryEvenWhenItsSourceIsMissing(t *testing.T) {
	tmp, repo, wt := newRealpathFixture(t)

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.CopyPaths = []string{"../victim/.vault_pass"}

	// Pre-flight: the source must genuinely be ABSENT, or this test degrades
	// into a duplicate of the source-present sibling and stops saying anything
	// about ordering. Nothing above creates <tmp>/victim; this guard is what
	// keeps a later edit from quietly reintroducing it.
	missingSource := filepath.Join(repo, cfg.Worktree.CopyPaths[0])
	if _, statErr := os.Stat(missingSource); !os.IsNotExist(statErr) {
		t.Fatalf("fixture collapsed: source %q must be absent (stat err = %v), else the missing-source path is never taken", missingSource, statErr)
	}

	// Reporting rather than fatal: the side-effect assertion below must still
	// run when a mutant reorders the check and copyIn returns nil.
	assertConfigError(t, copyInErr(&cfg, wt), notLocalRefusal)
	// Fail-closed still means fail-closed: a missing source does not license
	// creating the escaped directory on the way to skipping the entry.
	escapedDir := filepath.Join(tmp, "wt", "victim")
	if _, statErr := os.Stat(escapedDir); !os.IsNotExist(statErr) {
		t.Errorf("directory %q exists (stat err = %v), want absent", escapedDir, statErr)
	}
}

// TestCopyInPropagatesAResolveFailureRatherThanSkippingTheEntry covers the
// PARENT resolve-error branch this containment fix introduced — its sibling
// TestCopyInPropagatesATargetResolveFailureRatherThanAcceptingTheEntry covers
// the target's, and the two are separate tests because a fixture that fails
// both resolves at once leaves either branch individually survivable. Here the
// loop sits on a path component, so the parent resolve fails and the target
// resolve is never reached. It is reachable from config alone — a symlink loop
// anywhere in a copy target's parent chain reaches it — and swallowing it with
// a `continue` leaves a worktree silently coming up without its credential.
//
// The error must be NON-nil and NOT errs.ErrConfig, and that pairing is the
// whole assertion. Non-nil is the fail-closed claim; not-ErrConfig is what
// separates "the entry is illegal" from "the filesystem could not answer the
// question", and it also kills the subtler mutant: swallowing resolveErr and
// carrying on hands withinRoot an EMPTY resolvedParent, which reads as an
// escape and produces a confident ErrConfig refusal about the wrong thing.
func TestCopyInPropagatesAResolveFailureRatherThanSkippingTheEntry(t *testing.T) {
	_, repo, wt := newRealpathFixture(t)
	sourceDir := mustMkdirAll(t, filepath.Join(repo, "loop", "x"))
	// The source EXISTS and is regular, so the missing-source skip cannot be
	// what ends this run: the resolve failure is the only reason copyIn has
	// to stop.
	if err := os.WriteFile(filepath.Join(sourceDir, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(source): %v", err)
	}

	// A self-referential symlink: resolving anything THROUGH it fails, and
	// fspath.ResolvePrefix reports that rather than swallowing it.
	loop := filepath.Join(wt, "loop")
	mustSymlink(t, loop, loop)

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.CopyPaths = []string{"loop/x/.vault_pass"}

	assertNotConfigResolveError(t, copyInErr(&cfg, wt), "loop/x/.vault_pass")
	// Nothing was created: the loop link is all the worktree should contain.
	entries, readErr := os.ReadDir(wt)
	if readErr != nil {
		t.Fatalf("ReadDir(%q): %v", wt, readErr)
	}
	if len(entries) != 1 || entries[0].Name() != "loop" {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Errorf("worktree contents = %v, want only [loop] — a refused entry copies nothing", names)
	}
}

// TestCopyInSkipsAnEntryWhosePathCrossesARegularFile pins tevel-m9zu6.170: a
// copy_paths entry whose worktree path passes through a tracked REGULAR FILE
// (entry "infra/ansible/.vault_pass" with <wt>/infra a file) resolves with
// ENOTDIR, which fspath.ResolvePrefix treats like a missing component. The
// entry is therefore contained, and with its source absent too it reaches the
// ordinary missing-source skip: copyIn returns nil rather than a plain error
// that would escape every scheduler tick, and creates nothing.
func TestCopyInSkipsAnEntryWhosePathCrossesARegularFile(t *testing.T) {
	_, repo, wt := newRealpathFixture(t)
	infra := filepath.Join(wt, "infra")
	if err := os.WriteFile(infra, []byte("a regular file"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", infra, err)
	}
	if err := os.WriteFile(filepath.Join(repo, "infra"), []byte("a regular file"), 0o644); err != nil {
		t.Fatalf("WriteFile(repo infra): %v", err)
	}

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	if err := copyInErr(&cfg, wt); err != nil {
		t.Fatalf("copyIn = %v, want nil — a path through a regular file cannot exist, so the entry is skipped", err)
	}
	if got := listTree(t, wt); !slices.Equal(got, []string{".", "infra"}) {
		t.Errorf("worktree contents = %v, want only [infra] — a skipped entry creates nothing", got)
	}
}

// TestCopyInPropagatesATargetResolveFailureRatherThanAcceptingTheEntry is the
// sibling of the parent-resolve test above, and it exists because that test
// cannot hold this branch: with the loop on a path COMPONENT both resolves fail
// and either error path alone still produces the asserted text, so the target
// branch was individually survivable — replacing its `return fmt.Errorf` with
// `return nil` left the whole package green.
//
// The loop is on the target's LAST COMPONENT instead, with the parent
// RESOLVABLE AND CONTAINED, which is the input that reaches the target resolve
// with the parent comparison already satisfied. It is the real production entry,
// so this is config-reachable: a self-referential symlink tracked at mode 120000
// on the leaf path survives a clone.
//
// The assertion is the same pairing the parent test makes, for the same reason.
// Non-nil is fail-closed. NOT errs.ErrConfig is the load-bearing half here:
// accepting the entry on a resolve failure does not merely mis-report, it hands
// the entry to copyFile2's pre-existing-target refusal, which then produces a confident
// errs.ErrConfig about the target's MODE — an answer to a question the
// filesystem never managed to answer. Degrading the branch to
// `resolvedTarget = target` reads the same way: the unresolved spelling is
// inside the worktree, so the check passes and copyFile2 answers instead.
func TestCopyInPropagatesATargetResolveFailureRatherThanAcceptingTheEntry(t *testing.T) {
	_, repo, wt := newRealpathFixture(t)
	// The source EXISTS and is regular, so the missing-source skip cannot be
	// what ends this run — though the refusal precedes that skip either way.
	sourceDir := mustMkdirAll(t, filepath.Join(repo, "infra", "ansible"))
	if err := os.WriteFile(filepath.Join(sourceDir, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(source): %v", err)
	}

	// The parent exists and is an ordinary directory inside the worktree; the
	// LEAF is a self-referential symlink, so resolving the target is ELOOP
	// while resolving the parent succeeds.
	parent := mustMkdirAll(t, filepath.Join(wt, "infra", "ansible"))
	leaf := filepath.Join(parent, ".vault_pass")
	mustSymlink(t, leaf, leaf)

	// Pre-flight: the parent must RESOLVE and be CONTAINED, or this test is
	// exercising the parent branch again rather than the target's.
	if resolvedParent := mustResolve(t, parent); !withinRoot(wt, resolvedParent) {
		t.Fatalf("fixture: parent %q resolved to %q, want a path inside the worktree %q", parent, resolvedParent, wt)
	}

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	assertNotConfigResolveError(t, copyInErr(&cfg, wt), "infra/ansible/.vault_pass")
	// Nothing was written: the leaf is still the link the fixture planted, not
	// a regular file holding the credential.
	info, lstatErr := os.Lstat(leaf)
	if lstatErr != nil {
		t.Fatalf("Lstat(%q): %v", leaf, lstatErr)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("leaf %q mode = %s, want it left as the symlink the fixture planted", leaf, info.Mode())
	}
}

// TestCopyInPropagatesAWorktreeRootResolveFailureEvenWithNoCopyPaths covers
// the OTHER resolve-error branch, and the behavior change that comes with it:
// the worktree root is now resolved ONCE before the loop, so copyIn can fail
// on a worktree it cannot resolve even when CopyPaths is EMPTY, where the
// pre-fix code touched nothing and always returned nil. Empty CopyPaths is
// what pins the "before the loop" half — with an entry present the per-entry
// branch could account for the error instead.
//
// The mutant this kills is the tempting one: fall back to the UNRESOLVED
// worktree on rootErr and carry on. That leaves the suite green and
// misaligns the containment comparison, whose own doc says it is only sound
// when both sides are realpath output — so a symlinked worktree parent would
// make every legitimate entry read as an escape, or worse, an escape read as
// contained.
func TestCopyInPropagatesAWorktreeRootResolveFailureEvenWithNoCopyPaths(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(t.TempDir()): %v", err)
	}
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", repo, err)
	}
	wt := filepath.Join(tmp, "wtloop")
	if err := os.Symlink(wt, wt); err != nil {
		t.Fatalf("Symlink(%q -> itself): %v", wt, err)
	}

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.CopyPaths = nil

	err = copyInErr(&cfg, wt)
	if err == nil {
		t.Fatalf("copyIn: want an error when the worktree root cannot be resolved, got nil — the root resolve runs before the loop, so an empty CopyPaths does not excuse it")
	}
	if errors.Is(err, errs.ErrConfig) {
		t.Errorf("copyIn error = %v, want a non-config error — an unresolvable worktree is not an illegal copy_paths entry", err)
	}
	if !strings.Contains(err.Error(), "resolve worktree") {
		t.Errorf("copyIn error = %v, want it to name the worktree root resolve", err)
	}
}

// TestCopyInRefusesADegenerateEntryNamingTheWorktreeRootItself is invariant
// (e) and pins the MESSAGE. An entry that cleans to the worktree root — ".",
// "./", "./.", "a/.." all pass filepath.IsLocal — has the root as its target
// and the worktree's parent as its parent, so containment refuses it; the
// general escape message would then print the target and the root as the same
// path, which an operator cannot act on. Removing the distinct-message branch
// keeps the refusal and the error kind, so what goes red is the message.
// There is no side effect to observe: the source is the repo root, a
// directory, so a copyIn with no refusal at all would skip the entry.
func TestCopyInRefusesADegenerateEntryNamingTheWorktreeRootItself(t *testing.T) {
	for _, entry := range []string{".", "./", "./.", "a/.."} {
		t.Run("entry="+entry, func(t *testing.T) {
			tmp, repo, wt := newRealpathFixture(t)

			cfg := config.DefaultConfig(repo)
			cfg.Worktree.Root = filepath.Join(tmp, "wt")
			cfg.Worktree.CopyPaths = []string{entry}

			// Pre-flight: the entry must actually name the worktree root, or
			// the test is asserting a message on some other input entirely.
			if target := filepath.Join(wt, entry); target != wt {
				t.Fatalf("fixture collapsed: entry %q joins to %q, want the worktree root %q", entry, target, wt)
			}

			err := copyInErr(&cfg, wt)
			assertConfigError(t, err, "names the worktree")
			if err != nil && strings.Contains(err.Error(), "escapes the worktree") {
				t.Errorf("copyIn error = %v, want the degenerate-entry message rather than the general escape message, which prints the same path twice here", err)
			}
			names, readErr := os.ReadDir(wt)
			if readErr != nil {
				t.Fatalf("ReadDir(%q): %v", wt, readErr)
			}
			if len(names) != 0 {
				t.Errorf("worktree %q is not empty after the refusal (%d entries), want nothing written", wt, len(names))
			}
		})
	}
}

// TestCopyInRefusesANonLocalEntryLexically is invariant (a) as a table, plus
// invariant (e)'s empty entry: every entry filepath.IsLocal rejects — empty,
// absolute, a bare "..", a "../" escape, and one that escapes lexically through
// a symlinked component that the KERNEL would bring back inside
// ("gate/../../inner/.vault_pass" with <wt>/gate -> <wt>/deep/actual) — is
// refused with the IsLocal message and creates nothing. The last row is a
// deliberate design change: a kernel-applied ".." used to accept it; the
// lexical rule refuses it, so a spelling that walks out of the worktree is
// never legal whatever the links say. Drop the IsLocal check and every row
// reaches a different verdict: "" names the worktree, ".." and the escapes meet
// containment's message, and "/etc/x" nests under the worktree and is skipped
// as a missing source.
func TestCopyInRefusesANonLocalEntryLexically(t *testing.T) {
	for _, entry := range []string{"", "/etc/x", "..", "../victim/.vault_pass", "gate/../../inner/.vault_pass"} {
		t.Run("entry="+entry, func(t *testing.T) {
			tmp, repo, wt := newRealpathFixture(t)
			// Sources exist for every row that names a file, so no row can pass
			// by the missing-source skip.
			victimSource := filepath.Join(mustMkdirAll(t, filepath.Join(tmp, "victim")), ".vault_pass")
			if err := os.WriteFile(victimSource, []byte(containmentMarker), 0o600); err != nil {
				t.Fatalf("WriteFile(%q): %v", victimSource, err)
			}
			mustSymlink(t, mustMkdirAll(t, filepath.Join(repo, "deep", "actual")), filepath.Join(repo, "gate"))
			innerSource := filepath.Join(mustMkdirAll(t, filepath.Join(repo, "inner")), ".vault_pass")
			if err := os.WriteFile(innerSource, []byte(containmentMarker), 0o600); err != nil {
				t.Fatalf("WriteFile(%q): %v", innerSource, err)
			}
			mustSymlink(t, mustMkdirAll(t, filepath.Join(wt, "deep", "actual")), filepath.Join(wt, "gate"))
			before := listTree(t, filepath.Join(tmp, "wt"))

			cfg := config.DefaultConfig(repo)
			cfg.Worktree.Root = filepath.Join(tmp, "wt")
			cfg.Worktree.CopyPaths = []string{entry}

			assertConfigError(t, copyInErr(&cfg, wt), notLocalRefusal)
			if after := listTree(t, filepath.Join(tmp, "wt")); !slices.Equal(before, after) {
				t.Errorf("tree under <tmp>/wt changed from %v to %v — a refused entry must create nothing", before, after)
			}
		})
	}
}

// TestCopyInRefusesAnEntryWhoseParentEscapesEvenThoughTheTargetResolvesInside is
// invariant (d), still constructible with an IsLocal entry: "out/link", where
// <wt>/out is a symlink to <tmp>/wt/outdir (OUTSIDE the worktree) and
// <tmp>/wt/outdir/link points back at <wt>/inside. The parent resolves outside,
// the target resolves inside, so a target-only check would accept the entry and
// hand os.MkdirAll a directory the worktree does not contain. Dropping the
// parent conjunct reaches copyFile2 instead, which answers "already exists"
// about the leaf link — not the containment refusal asserted here.
func TestCopyInRefusesAnEntryWhoseParentEscapesEvenThoughTheTargetResolvesInside(t *testing.T) {
	tmp, repo, wt := newRealpathFixture(t)
	inside := mustMkdirAll(t, filepath.Join(wt, "inside"))
	outsideDir := mustMkdirAll(t, filepath.Join(tmp, "wt", "outdir"))
	mustSymlink(t, inside, filepath.Join(outsideDir, "link"))
	mustSymlink(t, outsideDir, filepath.Join(wt, "out"))
	sourceDir := mustMkdirAll(t, filepath.Join(repo, "out"))
	if err := os.WriteFile(filepath.Join(sourceDir, "link"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(source): %v", err)
	}

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.CopyPaths = []string{"out/link"}

	// Pre-flight: the parent and target resolves MUST disagree, or this test is
	// exercising an ordinary escape rather than the parent conjunct.
	root := mustResolve(t, wt)
	target := filepath.Join(wt, cfg.Worktree.CopyPaths[0])
	if resolvedParent := mustResolve(t, filepath.Dir(target)); withinRoot(root, resolvedParent) {
		t.Fatalf("fixture collapsed: the parent %q must land outside %q", resolvedParent, root)
	}
	if resolvedTarget := mustResolve(t, target); !withinRoot(root, resolvedTarget) {
		t.Fatalf("fixture collapsed: the target %q must land inside %q", resolvedTarget, root)
	}

	assertConfigError(t, copyInErr(&cfg, wt), "escapes the worktree")
	if names, err := os.ReadDir(inside); err != nil || len(names) != 0 {
		t.Errorf("ReadDir(%q) = %v, %v; want empty — nothing may be written through the link", inside, names, err)
	}
}
