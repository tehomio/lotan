package hubcloseout

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func treeFiles(t *testing.T, upstream, ref string) []string {
	t.Helper()
	return strings.Fields(git(t, upstream, "ls-tree", "-r", "--name-only", ref))
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// @spec-drift-reviewed: lotan-cxpa7.19
func TestRevertCommitRevertsAPlainCommitOntoANewBranch(t *testing.T) {
	upstream, work, repo := archiveUpstream(t)
	commitFile(t, work, "main", "version.txt", "v2\n")
	bump := git(t, work, "rev-parse", "main")
	commitFile(t, work, "main", "other.txt", "unrelated\n")
	tip := git(t, work, "rev-parse", "main")
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	req := RevertRequest{Commit: bump, Base: "main", Branch: "revert/v2"}

	res, err := mirrors.RevertCommit(context.Background(), repo, req)
	if err != nil || res.Conflict || res.Existed {
		t.Fatalf("RevertCommit = %+v, %v", res, err)
	}
	if got := git(t, upstream, "rev-parse", "refs/heads/revert/v2"); got != res.Head {
		t.Errorf("remote branch = %s, result head = %s", got, res.Head)
	}
	if got := git(t, upstream, "log", "-n", "1", "--format=%P", res.Head); got != tip {
		t.Errorf("revert parent = %s, want main's tip %s", got, tip)
	}
	if files := treeFiles(t, upstream, res.Head); slices.Contains(files, "version.txt") || !slices.Contains(files, "other.txt") {
		t.Errorf("reverted tree = %v, want other.txt kept and version.txt gone", files)
	}
	if got := git(t, upstream, "rev-parse", "refs/heads/main"); got != tip {
		t.Errorf("main moved to %s", got)
	}

	// A second call after a restart adopts the pushed branch and pushes nothing.
	again, err := mirrors.RevertCommit(context.Background(), repo, req)
	if err != nil || !again.Existed || again.Head != res.Head {
		t.Errorf("second RevertCommit = %+v, %v; want Existed at %s", again, err, res.Head)
	}
}

func TestRevertCommitRevertsAMergeAgainstItsFirstParent(t *testing.T) {
	upstream, work, repo := archiveUpstream(t)
	git(t, work, "checkout", "-b", "companion", "main")
	commitFile(t, work, "companion", "settings.txt", "s\n")
	git(t, work, "checkout", "main")
	git(t, work, "merge", "--no-ff", "-m", "Merge companion", "companion")
	git(t, work, "push", "origin", "main")
	merge := git(t, work, "rev-parse", "main")
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}

	res, err := mirrors.RevertCommit(context.Background(), repo, RevertRequest{Commit: merge[:12], Branch: "revert/companion"})
	if err != nil || res.Conflict {
		t.Fatalf("RevertCommit = %+v, %v", res, err)
	}
	if files := treeFiles(t, upstream, res.Head); slices.Contains(files, "settings.txt") {
		t.Errorf("reverted tree still has settings.txt: %v", files)
	}
}

func TestRevertCommitReportsAConflictAndPushesNothing(t *testing.T) {
	upstream, work, repo := archiveUpstream(t)
	commitFile(t, work, "main", "version.txt", "v2\n")
	bump := git(t, work, "rev-parse", "main")
	commitFile(t, work, "main", "version.txt", "v3\n") // built on the bump
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}

	res, err := mirrors.RevertCommit(context.Background(), repo, RevertRequest{Commit: bump, Branch: "revert/v2"})
	if err != nil || !res.Conflict || !slices.Equal(res.Files, []string{"version.txt"}) {
		t.Fatalf("RevertCommit = %+v, %v; want a conflict on version.txt", res, err)
	}
	if out := git(t, upstream, "branch", "--list", "revert/v2"); out != "" {
		t.Errorf("a conflicting revert pushed %q", out)
	}
}

func TestRevertCommitRefusals(t *testing.T) {
	upstream, work, repo := archiveUpstream(t)
	commitFile(t, work, "main", "version.txt", "v2\n")
	bump := git(t, work, "rev-parse", "main")
	epicOnly := git(t, work, "rev-parse", branch) // on the epic branch, not on main
	git(t, work, "checkout", "-b", "taken", "main")
	commitFile(t, work, "taken", "x.txt", "x\n")
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	ctx := context.Background()

	for name, tc := range map[string]struct {
		req  RevertRequest
		want error
	}{
		"commit not on base": {RevertRequest{Commit: epicOnly, Branch: "revert/x"}, ErrCommitNotOnDefaultBranch},
		"not a sha":          {RevertRequest{Commit: "main", Branch: "revert/x"}, ErrCommitNotOnDefaultBranch},
		"branch holds other": {RevertRequest{Commit: bump, Branch: "taken"}, ErrRevertBranchTaken},
	} {
		if _, err := mirrors.RevertCommit(ctx, repo, tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	for name, req := range map[string]RevertRequest{
		"branch is base": {Commit: bump, Branch: "main"},
		"option as ref":  {Commit: bump, Branch: "--force"},
		"traversal":      {Commit: bump, Branch: "a/../b"},
		"option as base": {Commit: bump, Base: "-x", Branch: "revert/x"},
		"empty branch":   {Commit: bump},
	} {
		if _, err := mirrors.RevertCommit(ctx, repo, req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if out := git(t, upstream, "branch", "--list", "revert/*"); out != "" {
		t.Errorf("a refused revert pushed %q", out)
	}
}
