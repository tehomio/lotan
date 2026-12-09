package worktreesweep

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

// Why real git: saveWork's guarantees are about what git does — which files
// `add -A` stages, whether update-ref's compare-and-swap refuses, which
// writes leave a reflog entry. A fake could only echo what these tests assume.
// Skipped ONLY when git is absent, never on euid: CI runs as uid 0.

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
}

// isolateGit keeps the operator's git configuration and any hook
// environment away from the fixture repositories.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, v := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
	} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Fatalf("unsetenv %s: %v", v, err)
		}
	}
}

// git runs one git command in dir and returns its trimmed stdout.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	result, err := process.Default.Run(append([]string{"git", "-C", dir}, args...), process.Options{})
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(result.Stdout)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	return string(data)
}

// fixture is a repository on main with a committed tracked.txt and a
// .gitignore ignoring *.log, plus a linked worktree.
type fixture struct {
	repo, tree string
}

// newFixture builds the repository and adds a worktree on a new branch, or
// detached at main when branch is empty.
func newFixture(t *testing.T, branch string) fixture {
	t.Helper()
	requireGit(t)
	isolateGit(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	repo := filepath.Join(root, "repo")
	tree := filepath.Join(root, "run-tree")
	git(t, root, "init", "-q", "-b", "main", repo)
	git(t, repo, "config", "user.name", "fixture")
	git(t, repo, "config", "user.email", "fixture@example.com")
	git(t, repo, "config", "commit.gpgsign", "false")
	writeFile(t, filepath.Join(repo, "tracked.txt"), "base\n")
	writeFile(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	if branch == "" {
		git(t, repo, "worktree", "add", "-q", "--detach", tree, "main")
	} else {
		git(t, repo, "worktree", "add", "-q", "-b", branch, tree, "main")
	}
	return fixture{repo: repo, tree: tree}
}

// dirty modifies the tracked file and adds one untracked and one ignored file.
func (f fixture) dirty(t *testing.T) {
	t.Helper()
	writeFile(t, filepath.Join(f.tree, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(f.tree, "new", "untracked.txt"), "untracked\n")
	writeFile(t, filepath.Join(f.tree, "debug.log"), "ignored\n")
}

// reflogMessages returns ref's reflog messages, newest first, one per entry
// (an entry written without -m has an empty message).
func reflogMessages(t *testing.T, repo, ref string) []string {
	t.Helper()
	out := git(t, repo, "reflog", "show", "--format=entry:%gs", ref, "--")
	if out == "" {
		return nil
	}
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, "entry:")
	}
	return lines
}

func TestHiddenRefForNamesTheBranchOrTheDetachedTreeDir(t *testing.T) {
	if got, want := hiddenRefFor("sched/fud870-8-7", "/x/tevel-sched-fud870-8-7"), "refs/shachar/reaped/sched/fud870-8-7"; got != want {
		t.Errorf("branch: got %q, want %q", got, want)
	}
	if got, want := hiddenRefFor("", "/x/tevel-sched-abc/"), "refs/shachar/reaped/detached/tevel-sched-abc"; got != want {
		t.Errorf("detached: got %q, want %q", got, want)
	}
}

func TestSaveWorkCommitsTrackedAndUntrackedButNotIgnoredFiles(t *testing.T) {
	f := newFixture(t, "sched/dirty")
	base := git(t, f.tree, "rev-parse", "HEAD")
	f.dirty(t)
	ref := hiddenRefFor("sched/dirty", f.tree)

	hash, err := saveWork(process.Default, f.repo, f.tree, ref)
	if err != nil {
		t.Fatalf("saveWork: %v", err)
	}

	if hash == base {
		t.Fatal("saveWork made no commit for a dirty tree")
	}
	if got := git(t, f.tree, "rev-parse", "HEAD"); got != hash {
		t.Errorf("tree HEAD = %s, want the saved commit %s", got, hash)
	}
	if got := git(t, f.repo, "rev-parse", "sched/dirty"); got != hash {
		t.Errorf("branch tip = %s, want the saved commit %s", got, hash)
	}
	if got := git(t, f.repo, "rev-parse", hash+"^"); got != base {
		t.Errorf("saved commit's parent = %s, want the tree's old HEAD %s", got, base)
	}
	files := strings.Split(git(t, f.repo, "show", "--name-only", "--format=", hash), "\n")
	slices.Sort(files)
	if want := []string{"new/untracked.txt", "tracked.txt"}; !slices.Equal(files, want) {
		t.Errorf("saved commit holds %v, want %v (the ignored debug.log must stay out)", files, want)
	}
	if got := git(t, f.repo, "show", "-s", "--format=%an <%ae>|%s", hash); got != "shachar-sweep <shachar-sweep@localhost>|shachar sweep: save uncommitted work" {
		t.Errorf("saved commit author|subject = %q", got)
	}
	if got := readFile(t, filepath.Join(f.tree, "debug.log")); got != "ignored\n" {
		t.Errorf("ignored file changed on disk: %q", got)
	}
	if got := git(t, f.repo, "rev-parse", ref); got != hash {
		t.Errorf("%s = %s, want %s", ref, got, hash)
	}
	if got := reflogMessages(t, f.repo, ref); len(got) != 1 {
		t.Errorf("reflog of %s = %q, want one entry", ref, got)
	}
}

func TestSaveWorkCommitsWhenTheRepoRequiresSigning(t *testing.T) {
	f := newFixture(t, "sched/signed")
	git(t, f.repo, "config", "commit.gpgsign", "true")
	git(t, f.repo, "config", "gpg.program", "false")
	base := git(t, f.tree, "rev-parse", "HEAD")
	f.dirty(t)
	ref := hiddenRefFor("sched/signed", f.tree)

	hash, err := saveWork(process.Default, f.repo, f.tree, ref)
	if err != nil {
		t.Fatalf("saveWork with commit.gpgsign=true and a failing gpg.program: %v", err)
	}

	if hash == base {
		t.Fatal("saveWork made no commit for a dirty tree")
	}
	if got := git(t, f.repo, "rev-parse", ref); got != hash {
		t.Errorf("%s = %s, want %s", ref, got, hash)
	}
}

func TestSaveWorkOfACleanTreeSavesTheBranchTipWithoutCommitting(t *testing.T) {
	f := newFixture(t, "sched/clean")
	writeFile(t, filepath.Join(f.tree, "work.txt"), "work\n")
	git(t, f.tree, "add", "-A")
	git(t, f.tree, "commit", "-q", "-m", "work")
	tip := git(t, f.tree, "rev-parse", "HEAD")
	ref := hiddenRefFor("sched/clean", f.tree)

	hash, err := saveWork(process.Default, f.repo, f.tree, ref)
	if err != nil {
		t.Fatalf("saveWork: %v", err)
	}

	if hash != tip {
		t.Errorf("saveWork = %s, want the branch tip %s", hash, tip)
	}
	if got := git(t, f.tree, "rev-parse", "HEAD"); got != tip {
		t.Errorf("tree HEAD moved to %s; a clean tree must get no new commit", got)
	}
	if got := git(t, f.repo, "rev-parse", ref); got != tip {
		t.Errorf("%s = %s, want the branch tip %s", ref, got, tip)
	}
}

func TestSaveWorkAgainMakesNoCommitAndRestartsTheRefAge(t *testing.T) {
	f := newFixture(t, "sched/again")
	f.dirty(t)
	ref := hiddenRefFor("sched/again", f.tree)

	t.Setenv("GIT_COMMITTER_DATE", "@1700000000 +0000")
	first, err := saveWork(process.Default, f.repo, f.tree, ref)
	if err != nil {
		t.Fatalf("first saveWork: %v", err)
	}
	t.Setenv("GIT_COMMITTER_DATE", "@1700086400 +0000")
	second, err := saveWork(process.Default, f.repo, f.tree, ref)
	if err != nil {
		t.Fatalf("second saveWork: %v", err)
	}

	if second != first {
		t.Errorf("second save = %s, want the first save's commit %s", second, first)
	}
	if got := git(t, f.tree, "rev-parse", "HEAD"); got != first {
		t.Errorf("tree HEAD = %s after a re-save; want no new commit (%s)", got, first)
	}
	if got := git(t, f.repo, "rev-parse", ref); got != first {
		t.Errorf("%s = %s, want %s", ref, got, first)
	}
	if got := reflogMessages(t, f.repo, ref); len(got) == 0 || got[0] != "shachar sweep: saved again" {
		t.Errorf("newest reflog entry of %s = %q, want %q first", ref, got, "shachar sweep: saved again")
	}
	refs, err := listHiddenRefs(process.Default, f.repo)
	if err != nil {
		t.Fatalf("listHiddenRefs: %v", err)
	}
	if len(refs) != 1 || !refs[0].Created.Equal(time.Unix(1700086400, 0)) {
		t.Errorf("listHiddenRefs = %+v, want %s created at the re-save (1700086400)", refs, ref)
	}
}

func TestSaveWorkRefusesARefHoldingOtherWorkAndChangesNothing(t *testing.T) {
	f := newFixture(t, "sched/conflict")
	ref := hiddenRefFor("sched/conflict", f.tree)
	emptyTree := git(t, f.repo, "hash-object", "-t", "tree", "-w", os.DevNull)
	unrelated := git(t, f.repo, "commit-tree", "-m", "unrelated", emptyTree)
	git(t, f.repo, "update-ref", ref, unrelated)
	f.dirty(t)
	headBefore := git(t, f.tree, "rev-parse", "HEAD")
	statusBefore := git(t, f.tree, "status", "--porcelain", "--ignored")

	hash, err := saveWork(process.Default, f.repo, f.tree, ref)

	if err == nil || !strings.Contains(err.Error(), "hidden ref "+ref+" already holds other work") {
		t.Fatalf("saveWork = (%q, %v), want the already-holds-other-work error", hash, err)
	}
	if got := git(t, f.tree, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("tree HEAD moved from %s to %s", headBefore, got)
	}
	if got := git(t, f.tree, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("index holds staged changes after a refused save: %q", got)
	}
	if got := git(t, f.tree, "status", "--porcelain", "--ignored"); got != statusBefore {
		t.Errorf("tree status changed:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if got := readFile(t, filepath.Join(f.tree, "tracked.txt")); got != "changed\n" {
		t.Errorf("tracked.txt = %q, want the unsaved edit kept", got)
	}
	if got := git(t, f.repo, "rev-parse", ref); got != unrelated {
		t.Errorf("%s = %s, want the unrelated commit %s left in place", ref, got, unrelated)
	}
}

func TestSaveWorkOfADetachedTreeSavesUnderDetached(t *testing.T) {
	f := newFixture(t, "")
	f.dirty(t)
	ref := hiddenRefFor("", f.tree)
	if want := "refs/shachar/reaped/detached/run-tree"; ref != want {
		t.Fatalf("hiddenRefFor = %q, want %q", ref, want)
	}

	hash, err := saveWork(process.Default, f.repo, f.tree, ref)
	if err != nil {
		t.Fatalf("saveWork: %v", err)
	}

	if got := git(t, f.repo, "rev-parse", ref); got != hash {
		t.Errorf("%s = %s, want %s", ref, got, hash)
	}
	if got := git(t, f.repo, "rev-parse", "main"); got == hash {
		t.Error("main moved to the detached tree's save commit")
	}
}

func TestListHiddenRefsReadsAgesFromTheReflogElseTheCommitDate(t *testing.T) {
	f := newFixture(t, "sched/list")
	t.Setenv("GIT_COMMITTER_DATE", "@1600000000 +0000")
	git(t, f.tree, "commit", "-q", "--allow-empty", "-m", "dated")
	tip := git(t, f.tree, "rev-parse", "HEAD")
	t.Setenv("GIT_COMMITTER_DATE", "@1700000000 +0000")
	logged := hiddenRefPrefix + "sched/list"
	git(t, f.repo, "update-ref", "--create-reflog", logged, tip, zeroID(tip))
	// refs/shachar is outside core.logAllRefUpdates' default namespaces, so
	// a plain update-ref leaves this one with no reflog.
	unlogged := hiddenRefPrefix + "detached/old"
	git(t, f.repo, "update-ref", unlogged, tip)
	if got := reflogMessages(t, f.repo, unlogged); len(got) != 0 {
		t.Fatalf("fixture: %s unexpectedly has a reflog %q", unlogged, got)
	}
	git(t, f.repo, "update-ref", "refs/heads/not-hidden", tip)

	refs, err := listHiddenRefs(process.Default, f.repo)
	if err != nil {
		t.Fatalf("listHiddenRefs: %v", err)
	}

	want := []hiddenRef{
		{Name: unlogged, Hash: tip, Created: time.Unix(1600000000, 0)},
		{Name: logged, Hash: tip, Created: time.Unix(1700000000, 0)},
	}
	if len(refs) != len(want) {
		t.Fatalf("listHiddenRefs = %+v, want %+v", refs, want)
	}
	for i := range want {
		if refs[i].Name != want[i].Name || refs[i].Hash != want[i].Hash || !refs[i].Created.Equal(want[i].Created) {
			t.Errorf("ref %d = %+v, want %+v", i, refs[i], want[i])
		}
	}
}

func TestListHiddenRefsReportsAGitFailure(t *testing.T) {
	requireGit(t)
	isolateGit(t)
	if refs, err := listHiddenRefs(process.Default, t.TempDir()); err == nil {
		t.Fatalf("listHiddenRefs outside a repository = %+v, want an error", refs)
	}
}

func TestDeleteHiddenRefIsGuardedAndIdempotent(t *testing.T) {
	f := newFixture(t, "sched/delete")
	tip := git(t, f.repo, "rev-parse", "main")
	ref := hiddenRefPrefix + "sched/delete"
	git(t, f.repo, "update-ref", "--create-reflog", ref, tip)

	if err := deleteHiddenRef(process.Default, f.repo, ref, zeroID(tip)[:len(tip)-1]+"1"); err == nil {
		t.Fatal("deleteHiddenRef with a stale hash succeeded; it must be guarded")
	}
	if got := git(t, f.repo, "rev-parse", ref); got != tip {
		t.Fatalf("%s = %q after a refused delete, want %s", ref, got, tip)
	}
	if err := deleteHiddenRef(process.Default, f.repo, ref, tip); err != nil {
		t.Fatalf("deleteHiddenRef: %v", err)
	}
	if got := git(t, f.repo, "for-each-ref", ref); got != "" {
		t.Fatalf("%s still exists after delete: %q", ref, got)
	}
	if err := deleteHiddenRef(process.Default, f.repo, ref, tip); err != nil {
		t.Errorf("deleteHiddenRef of an absent ref = %v, want success", err)
	}
}

func TestSaveWorkReturnsAFailedCommitBeforeUpdateRef(t *testing.T) {
	const repo, tree, ref = "/r/repo", "/r/tree", "refs/shachar/reaped/sched/x"
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", repo, "rev-parse", "--verify", "-q", ref}, "", 1)
	runner.Register([]string{"git", "-C", tree, "diff", "--cached", "--quiet"}, "", 1)
	runner.Register([]string{"git", "-C", tree, "-c", "user.name=shachar-sweep"}, "", 1)

	hash, err := saveWork(runner, repo, tree, ref)

	if err == nil {
		t.Fatalf("saveWork = %q, want the failed commit's error", hash)
	}
	if got := runner.CallsMatching("git", "-C", tree, "-c", "user.name=shachar-sweep"); len(got) != 1 {
		t.Fatalf("commit ran %d times, want 1: %v", len(got), runner.Calls)
	}
	for _, call := range runner.Calls {
		if slices.Contains(call, "update-ref") {
			t.Errorf("update-ref ran after a failed commit: %v", call)
		}
	}
}
