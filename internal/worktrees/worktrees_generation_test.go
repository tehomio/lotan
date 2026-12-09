package worktrees

import (
	"github.com/tehomio/lotan/internal/process"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestGenerationPaths(t *testing.T) {
	cfg := &config.Config{}
	cfg.RepoRoot = t.TempDir()
	cfg.Worktree.Root = ".."
	cfg.Worktree.NameTemplate = "tevel-sched-{slug}"
	cfg.Worktree.BranchTemplate = "sched/{slug}"
	p1, b1, err := PathsForGeneration(cfg, "tevel-abc.1", 1)
	if err != nil {
		t.Fatal(err)
	}
	p2, b2, err := PathsForGeneration(cfg, "tevel-abc.1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if p2 != p1+"-g2" || b2 != b1+"-g2" || GenerationSlug("tevel-abc.1", 2) != "abc-1-g2" {
		t.Fatal(p1, p2, b1, b2)
	}
	if PackageDirForGeneration(cfg.RepoRoot, "tevel-abc.1", 2) != filepath.Join(cfg.RepoRoot, ".worktrees", "tevel-abc.1", "g2") {
		t.Fatal("package path")
	}
	cfg.Worktree.NameTemplate = "{{slug}}"
	cfg.Worktree.BranchTemplate = "custom-{bead}"
	p, b, err := PathsForGeneration(cfg, "tevel-abc.1", 2)
	if err != nil || filepath.Base(p) != "{slug}-g2" || b != "custom-tevel-abc.1-g2" {
		t.Fatal(p, b, err)
	}
}

func TestEnsureGenerationDoesNotAdoptLegacy(t *testing.T) {
	cfg, repo := newTestConfig(t)
	old, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(old, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(old, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &process.RecordingRunner{}
	wt, err := EnsureForGeneration(cfg, "tevel-a1", 2, runner)
	if err != nil {
		t.Fatal(err)
	}
	if !wt.Created || wt.Path != old+"-g2" || wt.Branch != "sched/a1-g2" {
		t.Fatal(wt)
	}
	want := []string{"git", "-C", repo, "worktree", "add", wt.Path, "-b", wt.Branch, "origin/main"}
	if len(runner.Calls) < 2 || !slices.Equal(runner.Calls[1], want) {
		t.Fatal(runner.Calls)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "keep" {
		t.Fatal(err)
	}
}

func TestGenerationTemplateVariants(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.NameTemplate = "{{{slug}}}"
	cfg.Worktree.BranchTemplate = "{{slug}}-{slug}"
	p, b, err := PathsForGeneration(cfg, "tevel-a1", 3)
	if err != nil || filepath.Base(p) != "{a1-g3}" || b != "{slug}-a1-g3" {
		t.Fatal(p, b, err)
	}
	cfg.Worktree.NameTemplate = "name-{bead}"
	cfg.Worktree.BranchTemplate = "{{slug}}"
	p, b, err = PathsForGeneration(cfg, "tevel-a1", 3)
	if err != nil || filepath.Base(p) != "name-tevel-a1-g3" || b != "{slug}-g3" {
		t.Fatal(p, b, err)
	}
	p0, b0, err := PathsForGeneration(cfg, "tevel-a1", 0)
	if err != nil {
		t.Fatal(err)
	}
	p1, b1, err := Paths(cfg, "tevel-a1")
	if err != nil || p0 != p1 || b0 != b1 || GenerationSlug("tevel-a1", 0) != "a1" || PackageDirForGeneration(cfg.RepoRoot, "tevel-a1", 0) != filepath.Join(cfg.RepoRoot, ".worktrees", "tevel-a1") {
		t.Fatal(p0, p1, b0, b1, err)
	}
}
