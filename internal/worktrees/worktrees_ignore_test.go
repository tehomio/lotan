package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// callIndex returns the index in calls of the first call whose leading
// elements equal prefix, or -1.
func callIndex(calls [][]string, prefix ...string) int {
	for i, call := range calls {
		if len(call) >= len(prefix) && slices.Equal(call[:len(prefix)], prefix) {
			return i
		}
	}
	return -1
}

// ignoreFixture is the shared setup of the ignore-guard unit tests: the
// production copy_paths entry, its planted source, and the resolved paths.
func ignoreFixture(t *testing.T) (cfgRepo string, path string, run func(runner process.Runner) (Worktree, error)) {
	t.Helper()
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
	cfg.Worktree.SetupCommands = [][]string{{"mise", "trust"}}
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	return repo, path, func(runner process.Runner) (Worktree, error) {
		return Ensure(cfg, "tevel-a1", runner)
	}
}

// TestEnsureAsksGitWhetherEachCopiedTargetIsIgnored pins what Ensure ASKS git
// after a copy: the full argv, NoCheck (exit 1 is a verdict, not a failure),
// and the order add < check-ignore < setup.
func TestEnsureAsksGitWhetherEachCopiedTargetIsIgnored(t *testing.T) {
	_, path, run := ignoreFixture(t)
	runner := &process.RecordingRunner{}

	if _, err := run(runner); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	calls := runner.CallsMatching(GitBin, "-C", path, "check-ignore")
	want := [][]string{{GitBin, "-C", path, "check-ignore", "-q", "--", "./infra/ansible/.vault_pass"}}
	if len(calls) != len(want) || !slices.Equal(calls[0], want[0]) {
		t.Fatalf("check-ignore calls = %v, want %v", calls, want)
	}
	idx := callIndex(runner.Calls, GitBin, "-C", path, "check-ignore")
	if !runner.CallOptions[idx].NoCheck {
		t.Errorf("check-ignore Options.NoCheck = false, want true — exit 1 is a verdict")
	}
	add := callIndex(runner.Calls, GitBin, "-C", runner.Calls[0][2], "worktree", "add")
	setup := callIndex(runner.Calls, "mise", "trust")
	if add < 0 || setup < 0 || (add >= idx || idx >= setup) {
		t.Errorf("order: add=%d check-ignore=%d setup=%d, want add < check-ignore < setup", add, idx, setup)
	}
}

// TestEnsureRefusesAndTearsDownWhenACopiedTargetIsNotIgnored: exit 1 is a
// KindConfig refusal that takes the tree with it.
func TestEnsureRefusesAndTearsDownWhenACopiedTargetIsNotIgnored(t *testing.T) {
	repo, path, run := ignoreFixture(t)
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", path, "check-ignore"}, "", 1)

	_, err := run(runner)

	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("Ensure error = %v, want errs.ErrConfig", err)
	}
	for _, want := range []string{"which git does not ignore", "infra/ansible/.vault_pass"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Ensure error = %v, want it to contain %q", err, want)
		}
	}
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "remove", "--force", path); len(calls) != 1 {
		t.Errorf("`git worktree remove` ran %d time(s), want 1", len(calls))
	}
	if opts := runner.OptionsMatching("mise", "trust"); len(opts) != 0 {
		t.Errorf("the setup command ran %d time(s), want 0", len(opts))
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", path, statErr)
	}
}

// TestTheIgnoreGuardRemovesTheCopyEvenWhenTheTeardownFails: removeLanded is
// what still holds when `git worktree remove` fails and the tree survives.
func TestTheIgnoreGuardRemovesTheCopyEvenWhenTheTeardownFails(t *testing.T) {
	repo, path, run := ignoreFixture(t)
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", path, "check-ignore"}, "", 1)
	runner.Register([]string{GitBin, "-C", repo, "worktree", "remove"}, "", 1)

	_, err := run(runner)

	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("Ensure error = %v, want errs.ErrConfig", err)
	}
	if !strings.Contains(err.Error(), "could NOT be removed") {
		t.Errorf("Ensure error = %v, want the failed-teardown note", err)
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		t.Errorf("Lstat(%q) = %v, want the tree to still be there", path, statErr)
	}
	copied := filepath.Join(path, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Lstat(copied); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist — the copy must not outlive a refusal", copied, statErr)
	}
}

// TestEnsureTreatsAnIgnoreCheckGitCannotAnswerAsAPlainFailure: any exit other
// than 0/1 is not an illegal-entry verdict, but still fails closed.
func TestEnsureTreatsAnIgnoreCheckGitCannotAnswerAsAPlainFailure(t *testing.T) {
	repo, path, run := ignoreFixture(t)
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", path, "check-ignore"}, "", 128)

	_, err := run(runner)

	if err == nil {
		t.Fatal("Ensure: want an error, got nil")
	}
	if errors.Is(err, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want a plain error, not errs.ErrConfig", err)
	}
	if !strings.Contains(err.Error(), "check-ignore") {
		t.Errorf("Ensure error = %v, want it to name check-ignore", err)
	}
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "remove", "--force", path); len(calls) != 1 {
		t.Errorf("`git worktree remove` ran %d time(s), want 1", len(calls))
	}
	copied := filepath.Join(path, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Lstat(copied); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", copied, statErr)
	}
}

// TestEnsureDoesNotAskAboutAnEntryThatDidNotLand: a skipped entry copies
// nothing, so there is nothing to check.
func TestEnsureDoesNotAskAboutAnEntryThatDidNotLand(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
	runner := &process.RecordingRunner{}

	if _, err := Ensure(cfg, "tevel-a1", runner); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	for _, call := range runner.Calls {
		if slices.Contains(call, "check-ignore") {
			t.Errorf("unexpected check-ignore call %v", call)
		}
	}
}

// TestCopyInReportsWhereEachCopyLanded pins the resolved landing path through
// an inside-pointing directory-component symlink.
func TestCopyInReportsWhereEachCopyLanded(t *testing.T) {
	_, repo, wt := newRealpathFixture(t)
	cfg, _ := newTestConfig(t)
	cfg.RepoRoot = repo
	writeSecret(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	mustMkdirAll(t, filepath.Join(wt, "docs"))
	mustMkdirAll(t, filepath.Join(wt, "infra"))
	mustSymlink(t, filepath.Join(wt, "docs"), filepath.Join(wt, "infra", "ansible"))
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass", "missing/x", "a.txt"}

	landed, err := copyIn(cfg, wt)

	if err != nil {
		t.Fatalf("copyIn: %v", err)
	}
	want := []landedCopy{
		{entry: "infra/ansible/.vault_pass", rel: "docs/.vault_pass"},
		{entry: "a.txt", rel: "a.txt"},
	}
	if !slices.Equal(landed, want) {
		t.Errorf("landed = %+v, want %+v", landed, want)
	}
}

// TestTheIgnoreGuardRemovesEveryEarlierLandedCopyOnARefusal: the first entry
// is ignored (exit 0) and the second is not (exit 1); removeLanded must take
// out BOTH, not just the entry that failed or the last one.
func TestTheIgnoreGuardRemovesEveryEarlierLandedCopyOnARefusal(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "second.txt"), []byte("b"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass", "second.txt"}
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", path, "check-ignore", "-q", "--", "./infra/ansible/.vault_pass"}, "", 0)
	runner.Register([]string{GitBin, "-C", path, "check-ignore", "-q", "--", "./second.txt"}, "", 1)
	runner.Register([]string{GitBin, "-C", repo, "worktree", "remove"}, "", 1)

	_, err = Ensure(cfg, "tevel-a1", runner)

	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("Ensure error = %v, want errs.ErrConfig", err)
	}
	if !strings.Contains(err.Error(), "second.txt") {
		t.Errorf("Ensure error = %v, want it to name second.txt", err)
	}
	for _, rel := range []string{filepath.Join("infra", "ansible", ".vault_pass"), "second.txt"} {
		copied := filepath.Join(path, rel)
		if _, statErr := os.Lstat(copied); !os.IsNotExist(statErr) {
			t.Errorf("Lstat(%q) = %v, want IsNotExist — every landed copy must go", copied, statErr)
		}
	}
}

// failingCheckIgnoreRunner returns a runner-level error (as opposed to an
// exit code) for check-ignore calls only.
type failingCheckIgnoreRunner struct {
	*gitWorktreeRunner
	err error
}

func (r *failingCheckIgnoreRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 3 && argv[3] == "check-ignore" {
		return process.CommandResult{Argv: argv}, r.err
	}
	return r.gitWorktreeRunner.Run(argv, opts)
}

// TestEnsureTreatsARunnerErrorFromCheckIgnoreAsAPlainFailure: the runner
// itself failing is "git could not answer", never "ignored" and never a
// KindConfig refusal; the tree is still torn down.
func TestEnsureTreatsARunnerErrorFromCheckIgnoreAsAPlainFailure(t *testing.T) {
	repo, path, run := ignoreFixture(t)
	boom := errors.New("spawn exploded")
	runner := &failingCheckIgnoreRunner{gitWorktreeRunner: newGitWorktreeRunner(t), err: boom}

	_, err := run(runner)

	if err == nil {
		t.Fatal("Ensure: want an error, got nil")
	}
	if errors.Is(err, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want a plain error, not errs.ErrConfig", err)
	}
	if !errors.Is(err, boom) {
		t.Errorf("Ensure error = %v, want it to wrap the runner error", err)
	}
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "remove", "--force", path); len(calls) != 1 {
		t.Errorf("`git worktree remove` ran %d time(s), want 1", len(calls))
	}
	copied := filepath.Join(path, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Lstat(copied); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", copied, statErr)
	}
}

// TestEnsureTreatsGitMissingFromCheckIgnoreAsAPlainFailure: exit 127 (git not
// found) is likewise a plain, fail-closed error.
func TestEnsureTreatsGitMissingFromCheckIgnoreAsAPlainFailure(t *testing.T) {
	repo, path, run := ignoreFixture(t)
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", path, "check-ignore"}, "", 127)

	_, err := run(runner)

	if err == nil {
		t.Fatal("Ensure: want an error, got nil")
	}
	if errors.Is(err, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want a plain error, not errs.ErrConfig", err)
	}
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "remove", "--force", path); len(calls) != 1 {
		t.Errorf("`git worktree remove` ran %d time(s), want 1", len(calls))
	}
	copied := filepath.Join(path, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Lstat(copied); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", copied, statErr)
	}
}

// TestTheIgnoreGuardAsksAboutALiteralPathNotPathspecMagic pins the "./" prefix
// on every check-ignore argv: after `--` git still reads a leading ':' as
// pathspec magic, and "./" is what makes the name literal.
func TestTheIgnoreGuardAsksAboutALiteralPathNotPathspecMagic(t *testing.T) {
	runner := &process.RecordingRunner{}
	err := checkIgnored("/wt", landedCopy{entry: ":(top)keep", rel: ":(top)keep"}, runner)
	if err != nil {
		t.Fatalf("checkIgnored: %v", err)
	}
	want := []string{GitBin, "-C", "/wt", "check-ignore", "-q", "--", "./:(top)keep"}
	if len(runner.Calls) != 1 || !slices.Equal(runner.Calls[0], want) {
		t.Errorf("argv = %v, want %v", runner.Calls, want)
	}
}

// TestCopyInReturnsTheEarlierEntriesWhenALaterOneFails: the duplicated entry
// is refused at its second occurrence, and the first one's landing must still
// be reported, or nobody can remove it.
func TestCopyInReturnsTheEarlierEntriesWhenALaterOneFails(t *testing.T) {
	_, repo, wt := newRealpathFixture(t)
	cfg, _ := newTestConfig(t)
	cfg.RepoRoot = repo
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg.Worktree.CopyPaths = []string{"a.txt", "a.txt"}

	landed, err := copyIn(cfg, wt)

	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("copyIn error = %v, want errs.ErrConfig", err)
	}
	want := []landedCopy{{entry: "a.txt", rel: "a.txt"}}
	if !slices.Equal(landed, want) {
		t.Errorf("landed = %+v, want %+v", landed, want)
	}
}

// TestAMidLoopCopyRefusalRemovesTheEarlierCopyEvenWhenTheTeardownFails: the
// copy refusal path (not the ignore guard) must also clear what already landed.
func TestAMidLoopCopyRefusalRemovesTheEarlierCopyEvenWhenTheTeardownFails(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass", "infra/ansible/.vault_pass"}
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", repo, "worktree", "remove"}, "", 1)

	_, err = Ensure(cfg, "tevel-a1", runner)

	if !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "could NOT be removed") {
		t.Fatalf("Ensure error = %v, want a KindConfig refusal with the failed-teardown note", err)
	}
	copied := filepath.Join(path, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Lstat(copied); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist — the first copy must not outlive the refusal", copied, statErr)
	}
}

// TestRemoveLandedReportsACopyItCouldNotRemoveAndKeepsTheKind: a non-ENOENT
// failure is surfaced, an already-missing copy is not, and the refusal kind
// survives the join.
func TestRemoveLandedReportsACopyItCouldNotRemoveAndKeepsTheKind(t *testing.T) {
	wt := mustMkdirAll(t, filepath.Join(t.TempDir(), "wt"))
	// A non-empty directory at the landed path: os.Remove fails with ENOTEMPTY.
	mustMkdirAll(t, filepath.Join(wt, "stuck", "inner"))
	landed := []landedCopy{{entry: "gone", rel: "gone"}, {entry: "stuck", rel: "stuck"}}

	err := removeLanded(wt, landed)

	if err == nil || !strings.Contains(err.Error(), filepath.Join(wt, "stuck")) {
		t.Fatalf("removeLanded = %v, want an error naming the surviving copy", err)
	}
	if strings.Contains(err.Error(), filepath.Join(wt, "gone")) {
		t.Errorf("removeLanded = %v, an already-missing copy must not be reported", err)
	}
	refusal := errs.Configf("not ignored")
	if joined := alsoFailed(refusal, err); !errors.Is(joined, errs.ErrConfig) || !strings.Contains(joined.Error(), "survives") {
		t.Errorf("alsoFailed = %v, want a KindConfig error that mentions the survivor", joined)
	}
	if got := alsoFailed(refusal, nil); got != refusal {
		t.Errorf("alsoFailed(err, nil) = %v, want err unchanged", got)
	}
}
