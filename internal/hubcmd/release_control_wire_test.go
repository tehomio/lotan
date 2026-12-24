package hubcmd

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestMirrorHistoryListsWhatLandedOnTheDefaultBranchOldestFirst(t *testing.T) {
	remote := t.TempDir()
	gitIn(t, remote, "init", "-q", "-b", "main")
	commit := func(msg string) string {
		gitIn(t, remote, "commit", "-q", "--allow-empty", "-m", msg)
		return gitIn(t, remote, "rev-parse", "HEAD")[:40]
	}
	base := commit("feat: base (#1)")
	commit("fix(x): the fix (#7)")
	head := commit("chore(openspec): archive y")

	h := mirrorHistory{mirrors: &hubcloseout.Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}}
	repo := hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", GitRemoteURL: remote, DefaultBranch: "main"}
	got, err := h.MergedBetween(context.Background(), repo, base, head)
	if err != nil {
		t.Fatal(err)
	}
	want := []hubsupervisor.ReleaseMergedChange{{Subject: "fix(x): the fix (#7)"}, {Subject: "chore(openspec): archive y"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("MergedBetween = %+v, want %+v", got, want)
	}
	if _, err := h.MergedBetween(context.Background(), repo, "--upload-pack=x", head); err == nil {
		t.Fatal("a ref that is not a commit id was passed to git")
	}
}
