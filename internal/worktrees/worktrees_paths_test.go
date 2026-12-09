package worktrees

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/process"
)

func TestSlugsAreBranchAndPathSafe(t *testing.T) {
	cases := []struct {
		beadID string
		want   string
	}{
		{"tevel-kj73.1", "kj73-1"},
		{"tevel-A1_b", "a1-b"},
		// The stem is everything AFTER the FIRST hyphen, not the last.
		{"a-b-c", "b-c"},
		// Adversarial: a bead id engineered to produce a slug starting with
		// hyphens before the strip. Slugify's strings.Trim(s, "-") must
		// remove them, because the slug reaches argv as its own word (via
		// the worktree's name/branch templates) and a leading '-' there is
		// exactly the flag-injection shape refused elsewhere.
		{"tevel----force", "force"},
	}
	for _, tc := range cases {
		if got := Slugify(tc.beadID); got != tc.want {
			t.Errorf("Slugify(%q) = %q, want %q", tc.beadID, got, tc.want)
		}
	}
}

func TestRemoteOf(t *testing.T) {
	cases := []struct {
		baseRef string
		want    string
	}{
		{"origin/main", "origin"},
		{"main", "origin"},
		// The strings.Cut found-flag trap: "/" is present (found == true),
		// but the remainder after it is empty, so this must still fall
		// back to "origin" rather than returning found's "origin" by luck.
		{"origin/", "origin"},
		{"upstream/trunk", "upstream"},
		// The same trap with a DIFFERENT remote, where the bug would be
		// visible: a `found`-only implementation returns "upstream" here;
		// the correct answer is "origin".
		{"upstream/", "origin"},
	}
	for _, tc := range cases {
		if got := RemoteOf(tc.baseRef); got != tc.want {
			t.Errorf("RemoteOf(%q) = %q, want %q", tc.baseRef, got, tc.want)
		}
	}
}

func TestFormatTemplateHonoursDoubledBracesAsLiterals(t *testing.T) {
	fields := map[string]string{"slug": "s", "bead": "b"}

	got, err := formatTemplate("{{lit-{slug}-eral}}", fields)
	if err != nil {
		t.Fatalf("formatTemplate: %v", err)
	}
	if want := "{lit-s-eral}"; got != want {
		t.Errorf("formatTemplate(doubled braces) = %q, want %q", got, want)
	}
}

func TestFormatTemplateRefusesAnUnknownPlaceholder(t *testing.T) {
	fields := map[string]string{"slug": "s", "bead": "b"}

	// A strings.NewReplacer-based mutant leaves "{beed}" untouched and
	// returns a nil error; this assertion is what catches that: an unknown
	// placeholder must error, not silently emit the literal typo into a
	// worktree path/branch.
	_, err := formatTemplate("{beed}", fields)
	if err == nil {
		t.Fatalf("formatTemplate(unknown placeholder): want an error, got nil")
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("formatTemplate(unknown placeholder) error = %v, want errs.ErrConfig", err)
	}
}

// TestFormatTemplateRefusesAnUnbalancedBrace covers BOTH unbalanced arms.
// Only the lone-'{' case was asserted before, which left the lone-'}' arm
// replaceable by "write '}' as a literal and carry on" with the suite still
// green — and a malformed template would then have rendered a worktree
// directory name and branch instead.
//
// Note "{slug}}" in particular — the '{slug}' substitutes fine and it is the
// TRAILING lone '}' that is rejected, so this is not simply "contains a
// brace".
func TestFormatTemplateRefusesAnUnbalancedBrace(t *testing.T) {
	fields := map[string]string{"slug": "s", "bead": "b"}

	for _, tmpl := range []string{"{slug", "a}", "}", "a}b", "{slug}}"} {
		got, err := formatTemplate(tmpl, fields)
		if err == nil {
			t.Errorf("formatTemplate(%q) = (%q, nil): want an error", tmpl, got)
			continue
		}
		if !errors.Is(err, errs.ErrConfig) {
			t.Errorf("formatTemplate(%q) error = %v, want errs.ErrConfig", tmpl, err)
		}
	}
}

// TestPathsJoinsTheDefaultRelativeRootLexically exercises Worktree.Root at ITS
// SHIPPED DEFAULT, "..", with the repo root reached through a symlink whose
// target sits one level deeper (repo -> real/repo). filepath.Join applies the
// ".." lexically BEFORE any link is followed, so the worktree lands beside the
// repo's SPELLING (<tmp>/tevel-sched-kj73-1), not beside its realpath
// (<tmp>/real/tevel-sched-kj73-1, which a kernel-applied ".." would give).
func TestPathsJoinsTheDefaultRelativeRootLexically(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	actual := mustMkdirAll(t, filepath.Join(tmp, "real", "repo"))
	link := mustSymlink(t, actual, filepath.Join(tmp, "repo"))

	cfg := config.DefaultConfig(link)
	if cfg.Worktree.Root != ".." {
		t.Fatalf("Worktree.Root default = %q, want %q — this test is only meaningful at the real default", cfg.Worktree.Root, "..")
	}

	path, _, err := Paths(&cfg, "tevel-kj73.1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if want := filepath.Join(tmp, "tevel-sched-kj73-1"); path != want {
		t.Errorf("Paths path = %q, want %q", path, want)
	}
}

// TestPathsResolvesARelativeRootThroughASymlink is invariant (g)'s relative
// half: a relative Worktree.Root lands under the repo root, and the result is
// kernel-resolved, so a symlinked root directory is followed. Dropping the
// resolve leaves <repo>/wtlink/... and fails this.
func TestPathsResolvesARelativeRootThroughASymlink(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	repo := mustMkdirAll(t, filepath.Join(tmp, "repo"))
	realRoot := mustMkdirAll(t, filepath.Join(tmp, "elsewhere", "worktrees"))
	mustSymlink(t, realRoot, filepath.Join(repo, "wtlink"))

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = "wtlink"

	path, _, err := Paths(&cfg, "tevel-kj73.1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if want := filepath.Join(realRoot, "tevel-sched-kj73-1"); path != want {
		t.Errorf("Paths path = %q, want %q", path, want)
	}
}

// TestPathsLetsAnAbsoluteNameTemplateWin is invariant (g)'s absolute half: an
// absolute name_template is used as-is (resolved), NOT nested under the root
// the way filepath.Join(base, name) would nest it.
func TestPathsLetsAnAbsoluteNameTemplateWin(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	cfg, _ := newTestConfig(t)
	absReal := mustMkdirAll(t, filepath.Join(tmp, "abs", "real"))
	absLink := mustSymlink(t, absReal, filepath.Join(tmp, "abslink"))
	cfg.Worktree.NameTemplate = absLink + "/run-{slug}"

	path, _, err := Paths(cfg, "tevel-kj73.1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if want := filepath.Join(absReal, "run-kj73-1"); path != want {
		t.Errorf("Paths path = %q, want %q — an absolute name_template must win over Worktree.Root", path, want)
	}
}

// TestEnsurePropagatesAPathsFailureWithoutTouchingGit pins that Ensure
// returns Paths' error rather than discarding it and proceeding with the
// empty path and branch its failed call left behind.
func TestEnsurePropagatesAPathsFailureWithoutTouchingGit(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.NameTemplate = "tevel-sched-{beed}" // a typo: unknown placeholder
	runner := &process.RecordingRunner{}

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err == nil {
		t.Fatalf("Ensure = %+v, nil: want the template error to propagate", result)
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want errs.ErrConfig", err)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("Calls = %v, want empty — a path that could not be computed must not be fetched or added", runner.Calls)
	}
}

// TestPathsRefusesADanglingSymlinkRootAsAConfigError pins that a worktree
// root reached through a DANGLING symlink (worktree.root symlinked onto an
// unmounted disk) is an errs.ErrConfig refusal that still carries
// fspath.ErrDanglingSymlink: the scheduler's spawn gate abandons/releases a
// bead only on errs-family errors, so a plain error here would escape every
// tick after the claim. The link's target sits one level deeper than an
// existing directory, so only the dangling link — not a missing parent — is
// what makes it unresolvable.
func TestPathsRefusesADanglingSymlinkRootAsAConfigError(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	repo := mustMkdirAll(t, filepath.Join(tmp, "repo"))
	mount := mustMkdirAll(t, filepath.Join(tmp, "mnt"))
	mustSymlink(t, filepath.Join(mount, "unmounted", "worktrees"), filepath.Join(repo, "wtlink"))

	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = "wtlink"

	path, branch, err := Paths(&cfg, "tevel-kj73.1")
	if err == nil {
		t.Fatalf("Paths = %q, %q, nil: want a dangling-symlink refusal", path, branch)
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Paths error = %v, want errs.ErrConfig", err)
	}
	if !errors.Is(err, fspath.ErrDanglingSymlink) {
		t.Errorf("Paths error = %v, want fspath.ErrDanglingSymlink kept in the chain", err)
	}
}

// assertPlainWorktreeResolveError asserts a NON-dangling worktree-path
// resolve failure surfaced as itself: an error at all, NOT in the errs family
// (errs.ErrScheduler, so not errs.ErrConfig either), not a dangling-link
// refusal, and carrying filepath.EvalSymlinks' own report — so the resolve is
// what failed, not some later step.
func assertPlainWorktreeResolveError(t *testing.T, op string, err error) {
	t.Helper()
	if errors.Is(err, errs.ErrScheduler) {
		t.Errorf("%s error = %v, want a plain (non-errs) error — only a dangling symlink is a config refusal; a loop/EACCES is the filesystem failing to answer", op, err)
	}
	if errors.Is(err, errs.ErrConfig) {
		t.Errorf("%s error = %v, want it NOT to be errs.ErrConfig", op, err)
	}
	if errors.Is(err, fspath.ErrDanglingSymlink) {
		t.Errorf("%s error = %v, want the loop failure, not a dangling-link refusal", op, err)
	}
	if !strings.Contains(err.Error(), "EvalSymlinks") {
		t.Errorf("%s error = %v, want the resolve failure itself", op, err)
	}
}

// TestPathsKeepsANonDanglingResolveFailurePlain is the other half of the
// split Paths documents: only fspath.ErrDanglingSymlink becomes an
// errs.KindConfig refusal; any OTHER resolve failure (here a symlink loop) is
// returned unchanged. It kills the mutant that wraps every ResolvePrefix
// error in Paths as KindConfig, which the dangling-only tests above cannot
// see. Both entry points are covered — a looping worktree.root through Paths
// and a looping absolute name_template through Ensure — and Ensure must not
// run any git command.
func TestPathsKeepsANonDanglingResolveFailurePlain(t *testing.T) {
	t.Run("root through Paths", func(t *testing.T) {
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("EvalSymlinks(TempDir): %v", err)
		}
		repo := mustMkdirAll(t, filepath.Join(tmp, "repo"))
		// A self-referential symlink: resolving anything THROUGH it fails
		// with ELOOP, which is not a dangling link.
		loop := filepath.Join(repo, "wtloop")
		mustSymlink(t, loop, loop)

		cfg := config.DefaultConfig(repo)
		cfg.Worktree.Root = "wtloop"

		path, branch, err := Paths(&cfg, "tevel-kj73.1")
		if err == nil {
			t.Fatalf("Paths = %q, %q, nil: want the symlink-loop resolve failure", path, branch)
		}
		assertPlainWorktreeResolveError(t, "Paths", err)
	})

	t.Run("name_template through Ensure", func(t *testing.T) {
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("EvalSymlinks(TempDir): %v", err)
		}
		cfg, _ := newTestConfig(t)
		loop := filepath.Join(tmp, "absloop")
		mustSymlink(t, loop, loop)
		cfg.Worktree.NameTemplate = loop + "/run-{slug}"
		runner := &process.RecordingRunner{}

		result, err := Ensure(cfg, "tevel-a1", runner)
		if err == nil {
			t.Fatalf("Ensure = %+v, nil: want the symlink-loop resolve failure", result)
		}
		assertPlainWorktreeResolveError(t, "Ensure", err)
		if len(runner.Calls) != 0 {
			t.Errorf("Calls = %v, want empty — an unresolvable worktree path must not be fetched or added", runner.Calls)
		}
	})
}

// TestWithinRoot is the direct unit table for the containment predicate. It
// exists because withinRoot is a SECURITY BOUNDARY implemented as a string
// prefix test, and ways to get that test wrong — dropping the separator
// (HasPrefix(candidate, TrimSuffix(root, "/"))), dropping the TrimSuffix
// (HasPrefix(candidate, root+"/")) — are not reliably visible from the copyIn
// tests in worktrees_copy*_test.go, which is why the predicate is exercised
// directly.
//
// This predicate hand-rolls a string comparison where a component-wise
// containment check would be immune to the sibling-prefix trap, so only a test
// can hold it.
//
// The first row IS that trap: "/a/bc" merely starts with the characters of
// "/a/b" and must not count as contained.
func TestWithinRoot(t *testing.T) {
	cases := []struct {
		name      string
		root      string
		candidate string
		want      bool
	}{
		// A SIBLING whose name extends the root's. Dropping the separator
		// from the prefix test calls this contained, which would let a
		// copy_paths entry file the vault pass into a directory next to the
		// worktree.
		{"sibling sharing the root's name as a prefix", "/a/b", "/a/bc", false},
		{"the root itself", "/a/b", "/a/b", true},
		{"a child of the root", "/a/b", "/a/b/c", true},
		// The other direction: an ANCESTOR is not contained. This is what
		// makes the escape in TestCopyInRefusesAnEntryWhoseTargetEscapes-
		// TheWorktree ("../victim" landing in the worktree root's parent) a
		// refusal.
		{"an ancestor of the root", "/a/b", "/a", false},
		{"an unrelated absolute path", "/a/b", "/x", false},
		// The root embedded MID-PATH rather than at the front. Substituting
		// Contains for HasPrefix calls this contained, which would let a
		// resolved parent that merely embeds the worktree root pass the gate.
		{"the root embedded elsewhere in the candidate", "/a/b", "/x/a/b/c", false},
		// Root "/" is the case the TrimSuffix exists for: without it the
		// prefix is "//" and NOTHING matches, so a worktree at the
		// filesystem root would refuse every entry.
		{"everything is under root /", "/", "/anything", true},
		{"root / is itself", "/", "/", true},
	}
	for _, tc := range cases {
		if got := withinRoot(tc.root, tc.candidate); got != tc.want {
			t.Errorf("%s: withinRoot(%q, %q) = %v, want %v", tc.name, tc.root, tc.candidate, got, tc.want)
		}
	}
}
