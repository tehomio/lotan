package worktreesweep

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// snapshot records every path under root except skip: its type, size and
// modification time, a regular file's content hash and a symlink's target.
func snapshot(t *testing.T, root, skip string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == skip {
			return filepath.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		state := fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			state += fmt.Sprintf(" %x", sha256.Sum256(data))
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			state += " -> " + target
		}
		out[path] = state
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

// readOnlyGit reports whether a git argv is one of the reads the sweep may
// run.
func readOnlyGit(argv []string) bool {
	args := argv[1:]
	for len(args) >= 2 && (args[0] == "-C" || args[0] == "-c") {
		args = args[2:]
	}
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "rev-parse", "merge-base", "status", "for-each-ref":
		return true
	case "worktree":
		return len(args) > 1 && args[1] == "list"
	case "reflog":
		return len(args) > 1 && args[1] == "show"
	case "remote":
		return len(args) > 1 && args[1] == "get-url"
	}
	return false
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep plan and apply share one classification
func TestPlanWritesNothing(t *testing.T) {
	f := newSweepFixture(t)

	// A merged, clean tree whose tracked file's stat no longer matches the
	// index: a plain `git status` would refresh and rewrite that index.
	merged := f.tree(t, "merged", "tevel-merged", "main", true)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(merged, "tracked.txt"), future, future); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	f.closeBead("tevel-merged", 30*day)

	// A dirty, unmerged tree past its grace.
	unmerged := f.tree(t, "unmerged", "tevel-unmerged", "main", true)
	commit(t, unmerged, "work.txt")
	writeFile(t, filepath.Join(unmerged, "tracked.txt"), "changed\n")
	f.closeBead("tevel-unmerged", 30*day)

	// A closed goal with a merged tree and aged scratch, aged shared
	// scratch, an empty dir and an expired hidden ref.
	goal := filepath.Join(f.repo, ".worktrees", "tevel-goal")
	git(t, f.repo, "worktree", "add", "-q", "-b", "goal/build", filepath.Join(goal, "build"), "main")
	writeFile(t, filepath.Join(goal, "scratch", "a.txt"), "x\n")
	age(t, filepath.Join(goal, "scratch"), f.now.Add(-30*day))
	f.closeBead("tevel-goal", 30*day)
	writeFile(t, filepath.Join(f.repo, ".worktrees", "_briefs", "old.md"), "x\n")
	age(t, filepath.Join(f.repo, ".worktrees", "_briefs", "old.md"), f.now.Add(-30*day))
	mkdir(t, filepath.Join(f.root, "lotan-empty"))
	hiddenRefAt(t, f.repo, "refs/lotan/reaped/sched/gone", looseCommit(t, f.repo, "gone"), f.now.Add(-40*day))

	refsBefore := git(t, f.repo, "for-each-ref")
	filesBefore := snapshot(t, f.root, f.cfg.StateDir)

	report, err := f.sweeper().Plan()
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	reaps := 0
	for _, e := range report.Entries {
		if e.Verdict == VerdictReap {
			reaps++
		}
		if e.Outcome != "" {
			t.Errorf("Plan set Outcome on %+v", e)
		}
	}
	if reaps < 7 {
		t.Fatalf("only %d reap verdicts; the fixture no longer exercises every reap path: %+v", reaps, report.Entries)
	}

	for i, argv := range f.runner.calls {
		switch argv[0] {
		case "git":
			if !readOnlyGit(argv) {
				t.Errorf("Plan ran a git write: %v", argv)
			}
			if got := f.runner.opts[i].Env["GIT_OPTIONAL_LOCKS"]; got != "0" {
				t.Errorf("%v ran with GIT_OPTIONAL_LOCKS=%q, want 0", argv, got)
			}
		case github.Bin:
			if len(argv) < 3 || argv[1] != "pr" || argv[2] != "list" {
				t.Errorf("Plan ran a gh write: %v", argv)
			}
		default:
			t.Errorf("Plan ran %v", argv)
		}
	}
	if len(f.beads.Comments) != 0 || len(f.beads.Closed) != 0 || len(f.beads.Notes) != 0 {
		t.Errorf("Plan wrote to beads: comments %v, closed %v, notes %v", f.beads.Comments, f.beads.Closed, f.beads.Notes)
	}

	if refsAfter := git(t, f.repo, "for-each-ref"); refsAfter != refsBefore {
		t.Errorf("refs changed:\nbefore %s\nafter  %s", refsBefore, refsAfter)
	}
	filesAfter := snapshot(t, f.root, f.cfg.StateDir)
	for path, before := range filesBefore {
		if after, ok := filesAfter[path]; !ok || after != before {
			t.Errorf("%s changed: %q -> %q", path, before, after)
		}
	}
	for path := range filesAfter {
		if _, ok := filesBefore[path]; !ok {
			t.Errorf("%s appeared", path)
		}
	}

	// Anti-vacuity: without GIT_OPTIONAL_LOCKS=0 the same status does
	// rewrite that tree's index, so the unchanged index above is Plan's doing.
	index := git(t, merged, "rev-parse", "--path-format=absolute", "--git-path", "index")
	before := snapshot(t, index, "")[index]
	git(t, merged, "status", "--porcelain")
	if after := snapshot(t, index, "")[index]; after == before {
		t.Fatalf("a plain git status left %s unchanged; the fixture cannot detect an index write", index)
	}
}

func TestPlanReportsEveryEntrySortedByPath(t *testing.T) {
	f := newSweepFixture(t)
	f.tree(t, "b", "tevel-b", "main", true)
	f.tree(t, "a", "tevel-a", "main", true)
	writeFile(t, filepath.Join(f.repo, ".worktrees", "_briefs", "z.md"), "x\n")
	hiddenRefAt(t, f.repo, "refs/lotan/reaped/x", looseCommit(t, f.repo, "x"), f.now)

	report, err := f.sweeper().Plan()
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var paths []string
	for _, e := range report.Entries {
		paths = append(paths, e.Path)
	}
	want := []string{
		filepath.Join(f.root, "lotan-a"),
		filepath.Join(f.root, "lotan-b"),
		filepath.Join(f.repo, ".worktrees", "_briefs", "z.md"),
		"refs/lotan/reaped/x",
	}
	if strings.Join(paths, "\n") != strings.Join(want, "\n") {
		t.Errorf("Plan paths:\n%s\nwant:\n%s", strings.Join(paths, "\n"), strings.Join(want, "\n"))
	}
}

func TestPlanFailsWhenTheCandidatesCannotBeListed(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", cfg.RepoRoot, "worktree", "list"}, "", 128)
	s := New(Deps{Config: &cfg, Store: store.New(cfg, nil), Beads: beads.NewFake(), Runner: runner})

	report, err := s.Plan()
	if err == nil || !strings.Contains(err.Error(), "list registered worktrees") {
		t.Fatalf("Plan = %+v, %v; want the listing failure", report, err)
	}
	if len(report.Entries) != 0 {
		t.Errorf("entries alongside the error: %+v", report.Entries)
	}
	for _, opts := range runner.CallOptions {
		if opts.Env["GIT_OPTIONAL_LOCKS"] != "0" {
			t.Errorf("git ran without GIT_OPTIONAL_LOCKS=0")
		}
	}
}

func TestPlanFailsWhenTheHiddenRefsCannotBeListed(t *testing.T) {
	f := newSweepFixture(t)
	runner := &process.RecordingRunner{}
	porcelain := fmt.Sprintf("worktree %s\nHEAD %s\nbranch refs/heads/main\n\n", f.repo, f.base)
	runner.Register([]string{"git", "-C", f.repo, "worktree", "list"}, porcelain, 0)
	runner.Register([]string{"git", "-C", f.repo, "for-each-ref"}, "", 128)
	s := New(Deps{Config: &f.cfg, Store: f.st, Beads: f.beads, Runner: runner})

	if _, err := s.Plan(); err == nil || !strings.Contains(err.Error(), hiddenRefPrefix) {
		t.Fatalf("Plan error = %v; want the hidden-ref listing failure", err)
	}
}

func TestPlanNeedsConfigStoreAndBeads(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	for name, d := range map[string]Deps{
		"config": {Store: store.New(cfg, nil), Beads: beads.NewFake()},
		"store":  {Config: &cfg, Beads: beads.NewFake()},
		"beads":  {Config: &cfg, Store: store.New(cfg, nil)},
	} {
		if _, err := New(d).Plan(); !errors.Is(err, errIncomplete) {
			t.Errorf("without %s: Plan error = %v, want errIncomplete", name, err)
		}
	}
}
