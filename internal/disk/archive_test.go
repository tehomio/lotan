package disk

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors
func TestPruneArchivePreservesLiveWorktreeAndTrimsToWatermark(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	archiveDir := t.TempDir()
	liveWorktree := t.TempDir()
	goneWorktree := filepath.Join(t.TempDir(), "already-removed")

	mkArchive := func(name string, wt string, payloadBytes int, mod time.Time) {
		t.Helper()
		dir := filepath.Join(archiveDir, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		summary, _ := json.Marshal(map[string]string{"worktree": wt})
		if err := os.WriteFile(filepath.Join(dir, "summary.json"), summary, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), make([]byte, payloadBytes), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	// Protected aged archive: older than 30 days, but its worktree still exists on disk.
	mkArchive("run-live-wt", liveWorktree, 1000, now.AddDate(0, 0, -60))
	// Unprotected aged archive: older than 30 days, worktree is gone -> pruned by age.
	mkArchive("run-aged", goneWorktree, 1000, now.AddDate(0, 0, -45))
	// Recent archives pushing total over MaxBytes (3600 bytes -> 75% target = 2700 bytes).
	// After pruning run-aged (~1050 B), remaining is ~4150 B (> 3600); pruning run-recent-1
	// (~1550 B) brings remaining to ~2600 B (<= 2700), so run-recent-2 is preserved.
	mkArchive("run-recent-1", goneWorktree, 1500, now.AddDate(0, 0, -10))
	mkArchive("run-recent-2", goneWorktree, 1500, now.AddDate(0, 0, -2))

	// Dry-run plans without mutating disk.
	plan, err := PruneArchive(context.Background(), ArchiveOptions{
		ArchiveDir: archiveDir,
		MaxDays:    30,
		MaxBytes:   3600,
		DryRun:     true,
		Now:        now,
	})
	if err != nil {
		t.Fatalf("dry-run PruneArchive: %v", err)
	}
	if plan.ItemsRemoved != 2 {
		t.Fatalf("dry-run ItemsRemoved = %d, want 2 (run-aged + run-recent-1)", plan.ItemsRemoved)
	}
	if _, err := os.Stat(filepath.Join(archiveDir, "run-aged")); err != nil {
		t.Fatalf("dry-run deleted run-aged")
	}

	// Apply prunes run-aged and run-recent-1, keeping run-live-wt and run-recent-2.
	rep, err := PruneArchive(context.Background(), ArchiveOptions{
		ArchiveDir: archiveDir,
		MaxDays:    30,
		MaxBytes:   3600,
		DryRun:     false,
		Now:        now,
	})
	if err != nil {
		t.Fatalf("apply PruneArchive: %v", err)
	}
	if rep.ItemsRemoved != 2 {
		t.Fatalf("apply ItemsRemoved = %d, want 2", rep.ItemsRemoved)
	}
	for _, keep := range []string{"run-live-wt", "run-recent-2"} {
		if _, err := os.Stat(filepath.Join(archiveDir, keep)); err != nil {
			t.Errorf("expected %s to be preserved: %v", keep, err)
		}
	}
	for _, gone := range []string{"run-aged", "run-recent-1"} {
		if _, err := os.Stat(filepath.Join(archiveDir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be pruned, err=%v", gone, err)
		}
	}
}
