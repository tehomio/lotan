package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type gitMaintFakeRunner struct {
	commonDir string
	failMaint bool
	calls     [][]string
}

func (g *gitMaintFakeRunner) LookPath(string) (string, error) { return "/usr/bin/git", nil }

func (g *gitMaintFakeRunner) Run(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, []byte, error) {
	cmd := append([]string{name}, args...)
	g.calls = append(g.calls, cmd)
	if slices.Contains(args, "--git-common-dir") {
		return []byte(g.commonDir + "\n"), nil, nil
	}
	if slices.Contains(args, "maintenance") && g.failMaint {
		return nil, []byte("unsupported"), errors.New("exit status 1")
	}
	return nil, nil, nil
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors
func TestRunGitMaintenanceRespectsIntervalAndNeverPrunesNow(t *testing.T) {
	commonDir := filepath.Join(t.TempDir(), ".git")
	if err := os.MkdirAll(filepath.Join(commonDir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	runner := &gitMaintFakeRunner{commonDir: commonDir}

	rep, err := RunGitMaintenance(context.Background(), GitMaintOptions{
		RepoRoot:      "/repo",
		IntervalHours: 24,
		Now:           now,
		Runner:        runner,
	})
	if err != nil {
		t.Fatalf("first RunGitMaintenance: %v", err)
	}
	if rep.Skipped {
		t.Fatalf("first run should not skip: %+v", rep)
	}

	// Verify `git -C /repo maintenance run --auto` ran and never `--prune=now`.
	var ranMaint bool
	for _, c := range runner.calls {
		joined := strings.Join(c, " ")
		if strings.Contains(joined, "--prune=now") {
			t.Fatalf("forbidden --prune=now invoked: %s", joined)
		}
		if joined == "git -C /repo maintenance run --auto" {
			ranMaint = true
		}
	}
	if !ranMaint {
		t.Fatalf("expected git maintenance run --auto, got %v", runner.calls)
	}

	// Second run within 24h must skip via timestamp stamp.
	runner.calls = nil
	rep2, err := RunGitMaintenance(context.Background(), GitMaintOptions{
		RepoRoot:      "/repo",
		IntervalHours: 24,
		Now:           now.Add(6 * time.Hour),
		Runner:        runner,
	})
	if err != nil {
		t.Fatalf("second RunGitMaintenance: %v", err)
	}
	if !rep2.Skipped || rep2.SkipReason != "interval not elapsed" {
		t.Fatalf("second run = %+v, want skipped interval not elapsed", rep2)
	}

	// After 24h, it runs again.
	runner.calls = nil
	rep3, err := RunGitMaintenance(context.Background(), GitMaintOptions{
		RepoRoot:      "/repo",
		IntervalHours: 24,
		Now:           now.Add(25 * time.Hour),
		Runner:        runner,
	})
	if err != nil {
		t.Fatalf("third RunGitMaintenance: %v", err)
	}
	if rep3.Skipped {
		t.Fatalf("third run after interval should not skip: %+v", rep3)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors
func TestRunGitMaintenanceFallsBackToGCCruftAndSkipsWhenLocked(t *testing.T) {
	commonDir := filepath.Join(t.TempDir(), ".git")
	if err := os.MkdirAll(commonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	runner := &gitMaintFakeRunner{commonDir: commonDir, failMaint: true}

	// Lock contention skips non-blocking pass.
	unlock, err := AcquireLock(context.Background(), filepath.Join(commonDir, gitMaintLockFile), false)
	if err != nil {
		t.Fatal(err)
	}
	busyRep, err := RunGitMaintenance(context.Background(), GitMaintOptions{
		RepoRoot:      "/repo",
		IntervalHours: 24,
		BlockingLock:  false,
		Now:           now,
		Runner:        runner,
	})
	if err != nil {
		t.Fatalf("locked RunGitMaintenance: %v", err)
	}
	if !busyRep.Skipped || busyRep.SkipReason != "lock busy" {
		t.Fatalf("locked run = %+v, want skipped lock busy", busyRep)
	}
	unlock()

	// Once unlocked, fallback `git -C /repo gc --auto --cruft` runs.
	runner.calls = nil
	rep, err := RunGitMaintenance(context.Background(), GitMaintOptions{
		RepoRoot:      "/repo",
		IntervalHours: 24,
		Now:           now,
		Runner:        runner,
	})
	if err != nil {
		t.Fatalf("fallback RunGitMaintenance: %v", err)
	}
	if rep.Skipped {
		t.Fatalf("fallback run should succeed: %+v", rep)
	}
	var ranFallback bool
	for _, c := range runner.calls {
		if strings.Join(c, " ") == "git -C /repo gc --auto --cruft" {
			ranFallback = true
		}
	}
	if !ranFallback {
		t.Fatalf("expected gc --auto --cruft fallback, got %v", runner.calls)
	}
}
