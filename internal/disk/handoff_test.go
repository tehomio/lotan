package disk

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneHandoffArchiveDeletesOnlyAgedArchivedRegularMarkdown(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	root := filepath.Join(t.TempDir(), "handoffs")
	proj := filepath.Join(root, "proj")
	oldArchived := filepath.Join(proj, "archive", "old.md")
	freshArchived := filepath.Join(proj, "archive", "fresh.md")
	oldNotes := filepath.Join(proj, "archive", "old.txt")
	oldActive := filepath.Join(proj, "active-old.md")
	nested := filepath.Join(proj, "archive", "sub", "old.md")
	writeSizedFile(t, oldArchived, 100, now.Add(-45*day))
	writeSizedFile(t, freshArchived, 50, now.Add(-5*day))
	writeSizedFile(t, oldNotes, 10, now.Add(-45*day))
	writeSizedFile(t, oldActive, 70, now.Add(-60*day))
	writeSizedFile(t, nested, 10, now.Add(-45*day))
	outside := filepath.Join(t.TempDir(), "sentinel.md")
	writeSizedFile(t, outside, 500, now.Add(-90*day))
	link := filepath.Join(proj, "archive", "link.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	// A symlinked archive dir pointing outside must not be traversed.
	escape := t.TempDir()
	writeSizedFile(t, filepath.Join(escape, "victim.md"), 40, now.Add(-90*day))
	if err := os.MkdirAll(filepath.Join(root, "evil"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(escape, filepath.Join(root, "evil", "archive")); err != nil {
		t.Fatal(err)
	}

	rep, err := PruneHandoffArchive(context.Background(), HandoffArchiveOptions{HandoffsDir: root, MaxDays: 30, DryRun: true, Now: now})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if rep.Category != CategoryHandoffArchive || rep.ItemsRemoved != 1 || rep.ReclaimedBytes != 100 || rep.BytesBefore != 150 {
		t.Fatalf("dry-run report = %+v, want 1 reclaimable item / 100 of 150 bytes", rep)
	}
	if _, err := os.Stat(oldArchived); err != nil {
		t.Fatalf("dry-run deleted the archived handoff: %v", err)
	}

	rep, err = PruneHandoffArchive(context.Background(), HandoffArchiveOptions{HandoffsDir: root, MaxDays: 30, Now: now})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if rep.ItemsRemoved != 1 || rep.ReclaimedBytes != 100 || rep.BytesAfter != 50 {
		t.Fatalf("apply report = %+v, want 1 item / 100 bytes removed, 50 left", rep)
	}
	if _, err := os.Lstat(oldArchived); !os.IsNotExist(err) {
		t.Errorf("aged archived handoff survived: %v", err)
	}
	for _, keep := range []string{freshArchived, oldNotes, oldActive, nested, outside, link, filepath.Join(escape, "victim.md")} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("%s was touched: %v", keep, err)
		}
	}
}

func TestPruneHandoffArchiveMaxDaysZeroReportsBytesAndDeletesNothing(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "handoffs")
	old := filepath.Join(root, "proj", "archive", "old.md")
	writeSizedFile(t, old, 100, now.Add(-400*24*time.Hour))

	rep, err := PruneHandoffArchive(context.Background(), HandoffArchiveOptions{HandoffsDir: root, MaxDays: 0, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if rep.BytesBefore != 100 || rep.ItemsRemoved != 0 || rep.ReclaimedBytes != 0 {
		t.Fatalf("report = %+v, want 100 bytes measured and nothing removed", rep)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("MaxDays=0 deleted a handoff: %v", err)
	}
}

func TestPruneHandoffArchiveHugeMaxDaysKeepsFreshArchive(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "handoffs")
	fresh := filepath.Join(root, "proj", "archive", "fresh.md")
	writeSizedFile(t, fresh, 50, now.Add(-5*24*time.Hour))

	rep, err := PruneHandoffArchive(context.Background(), HandoffArchiveOptions{HandoffsDir: root, MaxDays: math.MaxInt64, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ItemsRemoved != 0 {
		t.Fatalf("MaxDays=MaxInt64 removed %d items, want 0", rep.ItemsRemoved)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("huge MaxDays deleted a 5-day-old archive: %v", err)
	}
}

func TestHandoffArchiveSkipsMissingAndSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	writeSizedFile(t, filepath.Join(real, "proj", "archive", "old.md"), 10, time.Unix(1, 0))
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ dir, reason string }{
		"unset":   {"", "path unset"},
		"missing": {filepath.Join(base, "missing"), "not present"},
		"symlink": {link, "not a real directory"},
	} {
		t.Run(name, func(t *testing.T) {
			rep, err := InspectHandoffArchive(context.Background(), tc.dir)
			if err != nil || !rep.Skipped || rep.SkipReason != tc.reason {
				t.Fatalf("Inspect = %+v, %v; want skipped %q", rep, err, tc.reason)
			}
			rep, err = PruneHandoffArchive(context.Background(), HandoffArchiveOptions{HandoffsDir: tc.dir, MaxDays: 1})
			if err != nil || !rep.Skipped || rep.SkipReason != tc.reason {
				t.Fatalf("Prune = %+v, %v; want skipped %q", rep, err, tc.reason)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(real, "proj", "archive", "old.md")); err != nil {
		t.Fatalf("symlinked root was pruned: %v", err)
	}
}
