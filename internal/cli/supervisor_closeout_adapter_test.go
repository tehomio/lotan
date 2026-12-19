package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// closeoutGit runs git in dir with a fixed identity and returns trimmed stdout.
func closeoutGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func closeoutCommit(t *testing.T, dir, file, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	closeoutGit(t, dir, "add", file)
	closeoutGit(t, dir, "commit", "-q", "-m", msg)
}

// closeoutRepo is a clone whose origin has main plus two branches off its
// first commit: conflict (edits file.txt, as main later does) and clean (adds
// its own file).
type closeoutRepo struct{ origin, work string }

func newCloseoutRepo(t *testing.T) closeoutRepo {
	t.Helper()
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.test")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	root := t.TempDir()
	r := closeoutRepo{origin: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work")}
	closeoutGit(t, root, "init", "-q", "--bare", "-b", "main", r.origin)
	closeoutGit(t, root, "clone", "-q", r.origin, r.work)
	closeoutGit(t, r.work, "checkout", "-q", "-b", "main")
	closeoutCommit(t, r.work, "file.txt", "base\n", "base")
	closeoutGit(t, r.work, "push", "-q", "origin", "main")
	for _, b := range []struct{ name, file, content string }{
		{"conflict", "file.txt", "feature\n"}, {"clean", "own.txt", "own\n"},
	} {
		closeoutGit(t, r.work, "checkout", "-q", "-b", b.name, "main")
		closeoutCommit(t, r.work, b.file, b.content, b.name)
		closeoutGit(t, r.work, "push", "-q", "origin", b.name)
	}
	closeoutGit(t, r.work, "checkout", "-q", "main")
	closeoutCommit(t, r.work, "file.txt", "main edit\n", "main edit")
	closeoutGit(t, r.work, "push", "-q", "origin", "main")
	return r
}

func openCloseoutTree(t *testing.T, g gitCloseout, repo, ref string) *gitCloseoutTree {
	t.Helper()
	tree, err := g.OpenTree(context.Background(), repo, ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tree.Close() })
	return tree.(*gitCloseoutTree)
}

func TestCloseoutAdapterMergeConflictAbortsCleanly(t *testing.T) {
	r := newCloseoutRepo(t)
	tree := openCloseoutTree(t, gitCloseout{run: process.Default}, r.work, "origin/conflict")
	headBefore := closeoutGit(t, tree.dir, "rev-parse", "HEAD")

	res, err := tree.Merge(context.Background(), "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Conflict || !slices.Equal(res.Files, []string{"file.txt"}) {
		t.Fatalf("merge = %+v, want a conflict on file.txt", res)
	}
	if status := closeoutGit(t, tree.dir, "status", "--porcelain"); status != "" {
		t.Errorf("the worktree is dirty after the abort:\n%s", status)
	}
	if state := closeoutGit(t, tree.dir, "rev-parse", "--git-path", "MERGE_HEAD"); fileExists(state) || fileExists(filepath.Join(tree.dir, state)) {
		t.Errorf("a merge is still in progress (%s)", state)
	}
	if head := closeoutGit(t, tree.dir, "rev-parse", "HEAD"); head != headBefore {
		t.Errorf("HEAD moved from %s to %s despite the aborted merge", headBefore, head)
	}
}

func TestCloseoutAdapterMergeAndFastForwardPush(t *testing.T) {
	r := newCloseoutRepo(t)
	g := gitCloseout{run: process.Default}
	ctx := context.Background()

	tree := openCloseoutTree(t, g, r.work, "origin/clean")
	branchTip := closeoutGit(t, tree.dir, "rev-parse", "HEAD")
	res, err := tree.Merge(ctx, "origin/main")
	if err != nil || res.Conflict {
		t.Fatalf("merge = %+v, %v; want a clean merge", res, err)
	}
	// The merge is a real two-parent commit on top of the branch: history is kept, not rewritten.
	if parents := closeoutGit(t, tree.dir, "rev-list", "--parents", "-n", "1", "HEAD"); len(strings.Fields(parents)) != 3 {
		t.Fatalf("HEAD = %q, want a merge commit with two parents", parents)
	}
	if err := tree.Push(ctx, "clean"); err != nil {
		t.Fatal(err)
	}
	if got, want := closeoutGit(t, r.origin, "rev-parse", "refs/heads/clean"), closeoutGit(t, tree.dir, "rev-parse", "HEAD"); got != want {
		t.Fatalf("origin clean = %s, want the merged HEAD %s", got, want)
	}
	if err := exec.Command("git", "-C", r.origin, "merge-base", "--is-ancestor", branchTip, "refs/heads/clean").Run(); err != nil {
		t.Fatalf("the push was not a fast-forward of the previous branch tip: %v", err)
	}
	if err := tree.Close(); err != nil || fileExists(tree.dir) {
		t.Fatalf("Close() = %v, worktree still exists = %v", err, fileExists(tree.dir))
	}

	// Someone else pushes to the branch between open and push: the fast-forward push must refuse to overwrite it.
	stale := openCloseoutTree(t, g, r.work, "origin/clean")
	other := filepath.Join(t.TempDir(), "other")
	closeoutGit(t, filepath.Dir(other), "clone", "-q", r.origin, other)
	closeoutGit(t, other, "checkout", "-q", "clean")
	closeoutCommit(t, other, "theirs.txt", "theirs\n", "theirs")
	closeoutGit(t, other, "push", "-q", "origin", "clean")
	closeoutCommit(t, stale.dir, "mine.txt", "mine\n", "mine")
	if err := stale.Push(ctx, "clean"); err == nil {
		t.Fatal("Push overwrote a branch that moved since the worktree was opened")
	}
	if got := closeoutGit(t, r.origin, "log", "--format=%s", "-1", "refs/heads/clean"); got != "theirs" {
		t.Errorf("origin clean tip = %q, want the other pusher's commit kept", got)
	}
}

func TestCloseoutAdapterRejectsUnsafeRefs(t *testing.T) {
	run := &process.RecordingRunner{}
	g := gitCloseout{run: run}
	if _, err := g.OpenTree(context.Background(), "/repo", "--upload-pack=x"); err == nil {
		t.Error("OpenTree accepted a ref that git would read as a flag")
	}
	if _, err := g.ChangeActive(context.Background(), "/repo", "origin/main", "../escape"); err == nil {
		t.Error("ChangeActive accepted an unsafe change name")
	}
	tree := archiveTree(t, run)
	if err := tree.Archive(context.Background(), "../x", "lotan-1"); err == nil {
		t.Error("Archive accepted an unsafe change name")
	}
	if len(run.Calls) != 0 {
		t.Errorf("unsafe input reached a subprocess: %v", run.Calls)
	}
}

func TestCloseoutAdapterMergeFailsWhenAbortFailsOnConflicts(t *testing.T) {
	dir := "/wt"
	run := &process.RecordingRunner{}
	run.Register([]string{"git", "-C", dir, "merge", "--no-edit", "origin/main"}, "", 1)
	run.Register([]string{"git", "-C", dir, "diff"}, "file.txt\n", 0)
	run.Register([]string{"git", "-C", dir, "merge", "--abort"}, "", 1)
	tree := &gitCloseoutTree{g: gitCloseout{run: run}, dir: dir}

	if res, err := tree.Merge(context.Background(), "origin/main"); err == nil {
		t.Fatalf("Merge = %+v, nil; want an error when the abort of a conflicted merge fails", res)
	}
}

func TestCloseoutAdapterChangeActiveReadsTheRef(t *testing.T) {
	r := newCloseoutRepo(t)
	if err := os.MkdirAll(filepath.Join(r.work, "openspec", "changes", "my-change"), 0o755); err != nil {
		t.Fatal(err)
	}
	closeoutCommit(t, r.work, "openspec/changes/my-change/proposal.md", "p\n", "add change")
	closeoutGit(t, r.work, "push", "-q", "origin", "main")
	g := gitCloseout{run: process.Default}

	for change, want := range map[string]bool{"my-change": true, "other-change": false} {
		got, err := g.ChangeActive(context.Background(), r.work, "origin/main", change)
		if err != nil || got != want {
			t.Errorf("ChangeActive(%s) = %v, %v; want %v", change, got, err, want)
		}
	}
}

func archiveTree(t *testing.T, run process.Runner) *gitCloseoutTree {
	t.Helper()
	repo := t.TempDir()
	script := filepath.Join(repo, ".lotan", "scripts", "openspec_archive.py")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/usr/bin/env python3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &gitCloseoutTree{g: gitCloseout{run: run}, repo: repo, dir: t.TempDir(), remote: "origin"}
}

func TestCloseoutAdapterArchiveParsesDeltaSpecUnsyncedRefusal(t *testing.T) {
	run := &process.RecordingRunner{}
	run.Register([]string{"python3"},
		`{"status": "refused", "reason": "delta-spec-unsynced", "detail": "specs/a.md differs"}`+"\n", 1)
	tree := archiveTree(t, run)

	err := tree.Archive(context.Background(), "my-change", "lotan-1")
	var refusal *supervisorflows.ArchiveRefusal
	if !errors.As(err, &refusal) || refusal.Reason != "delta-spec-unsynced" || refusal.Detail != "specs/a.md differs" {
		t.Fatalf("Archive error = %v, want an *ArchiveRefusal for delta-spec-unsynced", err)
	}
	argv := run.Calls[0]
	for _, want := range []string{"archive", "--change", "my-change", "--epic", "lotan-1"} {
		if !slices.Contains(argv, want) {
			t.Errorf("archive argv %v is missing %q", argv, want)
		}
	}
}

func TestCloseoutAdapterArchiveOtherFailuresAreNotRefusals(t *testing.T) {
	run := &process.RecordingRunner{}
	run.Register([]string{"python3"}, "Traceback: boom\n", 1)
	tree := archiveTree(t, run)

	err := tree.Archive(context.Background(), "my-change", "lotan-1")
	var refusal *supervisorflows.ArchiveRefusal
	if err == nil || errors.As(err, &refusal) {
		t.Fatalf("Archive error = %v, want a plain failure", err)
	}
}

func TestCloseoutAdapterPublishArchivePushesBranchAndOpensPR(t *testing.T) {
	r := newCloseoutRepo(t)
	gh := &process.RecordingRunner{}
	gh.Register([]string{"gh", "pr", "create"}, "https://github.com/o/r/pull/42\n", 0)
	tree := openCloseoutTree(t, gitCloseout{run: process.Default, gh: gh}, r.work, "origin/main")
	closeoutCommit(t, tree.dir, "archived.txt", "a\n", "archive")

	n, err := tree.PublishArchive(context.Background(), "openspec-archive/my-change", "main", "docs(openspec): archive my-change")
	if err != nil || n != 42 {
		t.Fatalf("PublishArchive = %d, %v; want PR 42", n, err)
	}
	if got, want := closeoutGit(t, r.origin, "rev-parse", "refs/heads/openspec-archive/my-change"), closeoutGit(t, tree.dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("archive branch = %s, want %s", got, want)
	}
	create := gh.Calls[0]
	for _, want := range []string{"--head", "openspec-archive/my-change", "--base", "main", "docs(openspec): archive my-change"} {
		if !slices.Contains(create, want) {
			t.Errorf("gh pr create argv %v is missing %q", create, want)
		}
	}
}

// closeoutSourceFixture is one local repository whose board holds an epic
// closeout in flight and a research drain, with a fake tracker.
func closeoutSourceFixture(t *testing.T) (*prodCloseoutSource, *beads.Fake, string) {
	t.Helper()
	root := t.TempDir()
	cfg := config.DefaultConfig(root)
	cfg.StateDir = t.TempDir()
	cfg.Supervisor.Closeout.Enabled = true
	st := store.New(cfg, nil)
	record := func(event string, data map[string]any) {
		if _, err := st.Record(config.SchedulerRunID, event, data, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
	}
	record(events.EpicCloseoutUpdated, closeout.Data(model.EpicCloseout{
		Epic: "lotan-e1", Stage: model.CloseoutAwaitingReleasePR, PRNumber: 5, ReleaseMode: "release-please",
		ReleasePRMerge: "auto", ReleasePRNumber: 9,
	}))
	record(events.FocusSet, map[string]any{
		"epic": "lotan-r1", "set_by": "research", "note": "research:my-change",
		events.FocusSetModeKey: events.FocusSetModeAdd,
	})

	tracker := beads.NewFake()
	tracker.Records["lotan-e1"] = beads.Bead("lotan-e1", "epic one",
		beads.WithField("metadata", `{"openspec_change":"epic-change"}`), beads.WithLabels([]string{"capability"}))
	tracker.Records["lotan-r1"] = beads.Bead("lotan-r1", "research epic")
	src := &prodCloseoutSource{
		targets: staticTargets{{RepoRoot: root, Local: true, Config: cfg}},
		beadsFor: func(config.Config) beads.Client {
			return tracker
		},
		lifecycle: func(_ string, labels []string) (lifecycleconfig.Effective, error) {
			eff := lifecycleconfig.Effective{}
			eff.TerminalGate.Value = "merged-pr"
			if slices.Contains(labels, "capability") {
				eff.TerminalGate.Value = "ready-pr"
			}
			return eff, nil
		},
	}
	return src, tracker, root
}

func TestCloseoutAdapterSourceListsInFlightEpicsAndFinishedResearch(t *testing.T) {
	src, _, root := closeoutSourceFixture(t)

	epics, err := src.Epics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(epics) != 2 {
		t.Fatalf("epics = %+v, want the closeout and the finished research drain", epics)
	}
	e, r := epics[0], epics[1]
	if e.Repo != root || e.Epic != "lotan-e1" || e.Stage != model.CloseoutAwaitingReleasePR || e.Change != "epic-change" ||
		e.Branch != "epic/lotan-e1" || e.BaseRef != "origin/main" || e.PRNumber != 5 ||
		e.TerminalGate != "ready-pr" || e.ReleaseMode != "release-please" || e.ReleasePRMerge != "auto" || e.ReleasePRNumber != 9 {
		t.Errorf("closeout epic = %+v", e)
	}
	if !r.Research || r.Epic != "lotan-r1" || r.Change != "my-change" || r.TerminalGate != "" {
		t.Errorf("research epic = %+v, want a research epic for change my-change with no gate", r)
	}
}

func TestCloseoutAdapterSourceSkipsDisabledRepositoriesAndClosesEpics(t *testing.T) {
	src, tracker, root := closeoutSourceFixture(t)
	targets := src.targets.(staticTargets)
	disabled := targets[0]
	disabled.Config.Supervisor.Closeout.Enabled = false
	src.targets = staticTargets{disabled}
	if epics, err := src.Epics(context.Background()); err != nil || len(epics) != 0 {
		t.Fatalf("epics = %+v, %v; want none for a repository with closeout disabled", epics, err)
	}

	src.targets = targets
	if err := src.CloseEpic(context.Background(), root, "lotan-r1", "done"); err != nil || !slices.Equal(tracker.Closed, []string{"lotan-r1"}) {
		t.Fatalf("CloseEpic: err=%v closed=%v", err, tracker.Closed)
	}
	if err := src.CloseEpic(context.Background(), "/elsewhere", "lotan-r1", "done"); err == nil {
		t.Error("CloseEpic closed an epic in a repository the supervisor does not manage")
	}
}
