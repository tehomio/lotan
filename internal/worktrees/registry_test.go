package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

var listArgv = []string{GitBin, "-C", "/repo", "worktree", "list", "--porcelain"}

func listConfig() *config.Config {
	cfg := config.DefaultConfig("/repo")
	return &cfg
}

func TestListParsesEveryPorcelainRecordKind(t *testing.T) {
	stdout := "worktree /repo\nHEAD aaa\nbranch refs/heads/main\n\n" +
		"worktree /gone/wt-1/\nHEAD bbb\nbranch refs/heads/sched/x\nlocked busy\n\n" +
		"worktree /gone/wt-2\nHEAD ccc\ndetached\nprunable gitdir file points to non-existent location\n\n" +
		"worktree /gone/bare.git\nbare\n\n\n"
	runner := &process.RecordingRunner{}
	runner.Register(listArgv, stdout, 0)

	got, err := List(listConfig(), runner)

	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []Registered{
		{Path: "/repo", Head: "aaa", Branch: "main"},
		{Path: "/gone/wt-1", Head: "bbb", Branch: "sched/x"},
		{Path: "/gone/wt-2", Head: "ccc", Detached: true, Prunable: true},
		{Path: "/gone/bare.git", Bare: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
	if calls := runner.CallsMatching(listArgv...); len(calls) != 1 {
		t.Errorf("git calls = %v, want exactly the one list call", runner.Calls)
	}
}

func TestListToleratesTrailingAndDoubledBlankLines(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(listArgv, "\nworktree /repo\nHEAD aaa\nbranch refs/heads/main\n\n\n\n", 0)

	got, err := List(listConfig(), runner)

	if err != nil || len(got) != 1 || got[0].Path != "/repo" || got[0].Branch != "main" {
		t.Errorf("List = %+v / %v, want the single primary record", got, err)
	}
}

func TestListACleanedPathKeepsGitsSpelling(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(listArgv, "worktree /a//b/./c\n", 0)

	got, err := List(listConfig(), runner)

	if err != nil || len(got) != 1 || got[0].Path != "/a/b/c" {
		t.Errorf("List = %+v / %v, want the Clean'ed path", got, err)
	}
}

func TestListAGitFailureIsAnErrorNotAnEmptyList(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: listArgv,
		Result: process.CommandResult{ReturnCode: 128, Stderr: "fatal: not a git repository"},
	})

	got, err := List(listConfig(), runner)

	if err == nil || got != nil {
		t.Fatalf("List = %+v / %v, want nil and an error", got, err)
	}
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("List error = %v, want git's reason", err)
	}
}

func TestListASuccessfulRunThatListsNothingIsAnError(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(listArgv, "\n", 0)

	if got, err := List(listConfig(), runner); err == nil {
		t.Errorf("List = %+v / nil, want an error: git always lists the primary worktree", got)
	}
}

func TestSiblingRootRelativeIsJoinedOntoTheRepoAndResolved(t *testing.T) {
	tmp, repo, _ := newRealpathFixture(t)
	mustSymlink(t, filepath.Join(tmp, "elsewhere"), filepath.Join(tmp, "link"))
	mustMkdirAll(t, filepath.Join(tmp, "elsewhere"))
	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = "../link/trees"

	got, err := SiblingRoot(&cfg)

	if err != nil {
		t.Fatalf("SiblingRoot: %v", err)
	}
	if want := filepath.Join(tmp, "elsewhere", "trees"); got != want {
		t.Errorf("SiblingRoot = %q, want %q (symlinked parent followed, missing leaf kept)", got, want)
	}
}

func TestSiblingRootAbsoluteIsUsedAsIs(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.Root = filepath.Join(mustResolve(t, filepath.Dir(cfg.RepoRoot)), "abs-root")

	got, err := SiblingRoot(cfg)

	if err != nil || got != cfg.Worktree.Root {
		t.Errorf("SiblingRoot = %q / %v, want %q", got, err, cfg.Worktree.Root)
	}
}

func TestSiblingRootAgreesWithTheDirectoryPathsPlacesATreeUnder(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.Root = "../wt-rel"

	root, err := SiblingRoot(cfg)
	if err != nil {
		t.Fatalf("SiblingRoot: %v", err)
	}
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}

	if filepath.Dir(path) != root {
		t.Errorf("Paths dir = %q, SiblingRoot = %q, want equal", filepath.Dir(path), root)
	}
}

func TestSiblingRootADanglingSymlinkIsAConfigRefusal(t *testing.T) {
	tmp, repo, _ := newRealpathFixture(t)
	mustSymlink(t, filepath.Join(tmp, "missing"), filepath.Join(tmp, "dangling"))
	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "dangling", "trees")

	_, err := SiblingRoot(&cfg)

	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("SiblingRoot error = %v, want errs.ErrConfig", err)
	}
}

func TestRemoveCleanNeverForcesAndPrunes(t *testing.T) {
	runner := &process.RecordingRunner{}

	removed, reason := RemoveClean(listConfig(), "/gone/wt", runner)

	if !removed || reason != "" {
		t.Errorf("RemoveClean = %v / %q, want removed", removed, reason)
	}
	want := [][]string{
		{GitBin, "-C", "/repo", "worktree", "remove", "/gone/wt"},
		{GitBin, "-C", "/repo", "worktree", "prune"},
	}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("calls = %v, want %v", runner.Calls, want)
	}
}

func TestRemoveCleanReturnsGitsRefusal(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: []string{GitBin, "-C", "/repo", "worktree", "remove"},
		Result: process.CommandResult{ReturnCode: 128, Stderr: "fatal: contains modified or untracked files"},
	})

	removed, reason := RemoveClean(listConfig(), "/gone/wt", runner)

	if removed || !strings.Contains(reason, "contains modified or untracked files") {
		t.Errorf("RemoveClean = %v / %q, want git's refusal", removed, reason)
	}
}

// addRegistered adds a linked worktree on its own branch under the config's
// worktree root and returns its path.
func addRegistered(t *testing.T, cfg *config.Config, repo, name string) string {
	t.Helper()
	path := filepath.Join(cfg.Worktree.Root, name)
	realGit(t, repo, "worktree", "add", "-b", "branch-"+name, path)
	return mustResolve(t, path)
}

func TestRemoveCleanRefusesADirtyTreeWithGitsReasonAndLeavesIt(t *testing.T) {
	cases := map[string]func(t *testing.T, wt string){
		"untracked file": func(t *testing.T, wt string) { writeFile(t, filepath.Join(wt, "scratch.txt"), "x\n") },
		"modified file":  func(t *testing.T, wt string) { writeFile(t, filepath.Join(wt, "docs", "a.md"), "changed\n") },
	}
	for name, dirty := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, repo := realRepo(t, ".vault_pass\n", false)
			wt := addRegistered(t, cfg, repo, "dirty")
			dirty(t, wt)

			removed, reason := RemoveClean(cfg, wt, nil)

			if removed {
				t.Fatalf("RemoveClean removed a dirty tree")
			}
			if !strings.Contains(reason, "untracked files") || !strings.Contains(reason, "--force") {
				t.Errorf("reason = %q, want git's own refusal text", reason)
			}
			if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
				t.Errorf("the tree was not left in place: %v", err)
			}
			listed, err := List(cfg, nil)
			if err != nil || !hasPath(listed, wt) {
				t.Errorf("List = %+v / %v, want the dirty tree still registered", listed, err)
			}
		})
	}
}

func TestRemoveCleanRemovesACleanTree(t *testing.T) {
	cfg, repo := realRepo(t, ".vault_pass\n", false)
	wt := addRegistered(t, cfg, repo, "clean")

	removed, reason := RemoveClean(cfg, wt, nil)

	if !removed || reason != "" {
		t.Fatalf("RemoveClean = %v / %q, want removed", removed, reason)
	}
	if _, err := os.Lstat(wt); !os.IsNotExist(err) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", wt, err)
	}
	if listed, err := List(cfg, nil); err != nil || hasPath(listed, wt) {
		t.Errorf("List = %+v / %v, want the tree unregistered", listed, err)
	}
}

func hasPath(listed []Registered, path string) bool {
	for _, r := range listed {
		if r.Path == path {
			return true
		}
	}
	return false
}

func findPath(t *testing.T, listed []Registered, path string) Registered {
	t.Helper()
	for _, r := range listed {
		if r.Path == path {
			return r
		}
	}
	t.Fatalf("List = %+v, want a record for %q", listed, path)
	return Registered{}
}

func TestListAndVerifyIdentityOnARealWorktree(t *testing.T) {
	cfg, repo := realRepo(t, ".vault_pass\n", false)
	wt := addRegistered(t, cfg, repo, "live")

	listed, err := List(cfg, nil)

	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := findPath(t, listed, wt)
	if got.Branch != "branch-live" || got.Detached || got.Bare || got.Prunable || got.Head == "" {
		t.Errorf("record = %+v, want branch-live, attached, not bare, not prunable, with a HEAD", got)
	}
	if primary := findPath(t, listed, mustResolve(t, repo)); primary.Branch != "main" {
		t.Errorf("primary record = %+v, want it listed on main", primary)
	}
	for name, path := range map[string]string{"worktree": wt, "primary": repo, "via a symlink": mustSymlink(t, wt, filepath.Join(filepath.Dir(repo), "alias"))} {
		if ok, err := VerifyIdentity(nil, repo, path); err != nil || !ok {
			t.Errorf("VerifyIdentity(%s) = %v / %v, want true", name, ok, err)
		}
	}
}

func TestVerifyIdentityAPathThatDoesNotExistIsFalseWithoutAnError(t *testing.T) {
	cfg, repo := realRepo(t, ".vault_pass\n", false)

	ok, err := VerifyIdentity(nil, repo, filepath.Join(cfg.Worktree.Root, "never-made"))

	if ok || err != nil {
		t.Errorf("VerifyIdentity = %v / %v, want false / nil", ok, err)
	}
}

func TestVerifyIdentityADirectoryRecreatedAtARegisteredPathIsFalse(t *testing.T) {
	cfg, repo := realRepo(t, ".vault_pass\n", false)
	wt := addRegistered(t, cfg, repo, "recreated")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	mustMkdirAll(t, wt)

	listed, err := List(cfg, nil)

	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := findPath(t, listed, wt)
	if got.Prunable {
		t.Errorf("record = %+v, want not Prunable while the path exists", got)
	}
	if ok, err := VerifyIdentity(nil, repo, wt); err != nil || ok {
		t.Errorf("VerifyIdentity = %v / %v, want false (a plain dir, not the checkout)", ok, err)
	}

	if err := os.RemoveAll(wt); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	listed, err = List(cfg, nil)
	if err != nil {
		t.Fatalf("List after delete: %v", err)
	}
	if got := findPath(t, listed, wt); !got.Prunable {
		t.Errorf("record = %+v, want Prunable once the path is gone", got)
	}
}

func TestVerifyIdentityAnEnclosingCheckoutOrAnotherRepoIsFalse(t *testing.T) {
	_, repo := realRepo(t, ".vault_pass\n", false)
	inside := mustMkdirAll(t, filepath.Join(repo, "docs", "plain"))
	other := mustMkdirAll(t, filepath.Join(filepath.Dir(repo), "other"))
	realGit(t, other, "init", "-b", "main")

	for name, path := range map[string]string{"inside the repo": inside, "another repo": other} {
		if ok, err := VerifyIdentity(nil, repo, path); err != nil || ok {
			t.Errorf("VerifyIdentity(%s) = %v / %v, want false / nil", name, ok, err)
		}
	}
}
