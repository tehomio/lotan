package openspecarchive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func write(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepo builds a repo with a synced capability spec and an unarchived change
// whose delta spec is either synced (ADDED A, already in target) or not (ADDED B).
func newRepo(t *testing.T, deltaReq string) string {
	t.Helper()
	requireGit(t)
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.name", "t")
	git(t, dir, "config", "user.email", "t@example.com")
	write(t, filepath.Join(dir, "openspec/specs/cap/spec.md"), "# cap\n\n### Requirement: A\nbody\n")
	write(t, filepath.Join(dir, "openspec/changes/chg/proposal.md"), "why\n")
	write(t, filepath.Join(dir, "openspec/changes/chg/specs/cap/spec.md"),
		"## ADDED Requirements\n\n### Requirement: "+deltaReq+"\nbody\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "baseline")
	return dir
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-side async PR closeout worker over detached mirror worktrees
// @spec-drift-reviewed: pr-sync-conflicts-only
func TestArchiveSyncedMovesAndCommitsSkippingHooks(t *testing.T) {
	requireGit(t)
	hookSetups := map[string]func(t *testing.T, dir string){
		"git-hooks-dir": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, ".git/hooks/pre-commit"), "#!/bin/sh\nexit 1\n")
			if err := os.Chmod(filepath.Join(dir, ".git/hooks/pre-commit"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"configured-hooksPath": func(t *testing.T, dir string) {
			hd := filepath.Join(dir, "myhooks")
			write(t, filepath.Join(hd, "pre-commit"), "#!/bin/sh\nexit 1\n")
			if err := os.Chmod(filepath.Join(hd, "pre-commit"), 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, dir, "config", "core.hooksPath", hd)
		},
	}
	for name, setup := range hookSetups {
		t.Run(name, func(t *testing.T) {
			dir := newRepo(t, "A")
			setup(t, dir)
			res, err := Archive(context.Background(), process.Default, dir, "chg", "lotan-fhux")
			if err != nil {
				t.Fatalf("Archive: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "openspec/changes/chg")); !os.IsNotExist(err) {
				t.Fatalf("change dir still present: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, res.ArchivePath)); err != nil {
				t.Fatalf("archive dir missing: %v", err)
			}
			if !strings.HasSuffix(res.ArchivePath, "-chg") {
				t.Fatalf("ArchivePath = %q", res.ArchivePath)
			}
			subject := git(t, dir, "log", "-1", "--format=%s%n%b")
			if !strings.Contains(subject, "docs(openspec): archive chg") || !strings.Contains(subject, "Epic: lotan-fhux") {
				t.Fatalf("commit message = %q", subject)
			}
			head := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
			if res.CommitSHA != head {
				t.Fatalf("CommitSHA = %q, HEAD = %q", res.CommitSHA, head)
			}
		})
	}
}

func TestArchiveUnsyncedDeltaRefusesWithoutTouchingTree(t *testing.T) {
	dir := newRepo(t, "B")
	before := git(t, dir, "status", "--porcelain")
	_, err := Archive(context.Background(), process.Default, dir, "chg", "")
	var ref *supervisorflows.ArchiveRefusal
	if !errors.As(err, &ref) || ref.Reason != "delta-spec-unsynced" {
		t.Fatalf("err = %v, want ArchiveRefusal delta-spec-unsynced", err)
	}
	if after := git(t, dir, "status", "--porcelain"); after != before {
		t.Fatalf("tree changed on refusal:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := os.Stat(filepath.Join(dir, "openspec/changes/chg/proposal.md")); err != nil {
		t.Fatalf("change dir moved on refusal: %v", err)
	}
}

func TestDeltaSyncedFailsClosed(t *testing.T) {
	target := []byte("# cap\n\n### Requirement: A\nbody a\n\n### Requirement: B\nbody b\n")
	cases := []struct {
		name  string
		delta string
		want  bool
	}{
		{"modified body differs is unsynced", "## MODIFIED Requirements\n\n### Requirement: A\nnew body\n", false},
		{"modified identical body is synced", "## MODIFIED Requirements\n\n### Requirement: A\nbody a  \n", true},
		{"removed present is unsynced", "## REMOVED Requirements\n\n### Requirement: B\n", false},
		{"zero verifiable checks is unsynced", "## ADDED Requirements\n\nprose only\n", false},
		{"incomplete rename is unsynced", "## RENAMED Requirements\n\n- FROM: `### Requirement: A`\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deltaSynced([]byte(tc.delta), target); got != tc.want {
				t.Fatalf("deltaSynced = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestArchiveRefusesSymlinkedDeltaSpec(t *testing.T) {
	dir := newRepo(t, "A")
	spec := filepath.Join(dir, "openspec/changes/chg/specs/cap/spec.md")
	other := filepath.Join(dir, "outside.md")
	write(t, other, "## ADDED Requirements\n\n### Requirement: A\nbody\n")
	if err := os.Remove(spec); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, spec); err != nil {
		t.Fatal(err)
	}
	_, err := Archive(context.Background(), process.Default, dir, "chg", "")
	var ref *supervisorflows.ArchiveRefusal
	if !errors.As(err, &ref) || ref.Reason != "symlink-not-allowed" {
		t.Fatalf("err = %v, want ArchiveRefusal symlink-not-allowed", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "openspec/changes/chg/proposal.md")); err != nil {
		t.Fatalf("change dir moved on refusal: %v", err)
	}
}
