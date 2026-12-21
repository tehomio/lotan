package hubstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestDefectStoreBehavior(t *testing.T) {
	ctx := context.Background()
	s := sqliteBackend(t)

	// Deploy soaks: active & last healthy selection.
	if _, ok, err := s.ActiveDeploySoak(ctx, "o/r"); err != nil || ok {
		t.Fatalf("expected no active soak, got ok=%v err=%v", ok, err)
	}
	if err := s.UpsertDeploySoak(ctx, DeploySoak{
		SoakID: "s1", HubRepoID: "o/r", Adapter: "k8s", DeploySHA: "sha1",
		Status: "healthy", StartedAt: t0, SoakEndsAt: t0.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDeploySoak(ctx, DeploySoak{
		SoakID: "s2", HubRepoID: "o/r", Adapter: "k8s", DeploySHA: "sha2",
		Status: "soaking", StartedAt: t0.Add(2 * time.Minute), SoakEndsAt: t0.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	active, ok, err := s.ActiveDeploySoak(ctx, "o/r")
	if err != nil || !ok || active.SoakID != "s2" {
		t.Fatalf("ActiveDeploySoak = (%+v, %v, %v)", active, ok, err)
	}
	healthy, ok, err := s.LastHealthyDeploySoak(ctx, "o/r")
	if err != nil || !ok || healthy.SoakID != "s1" {
		t.Fatalf("LastHealthyDeploySoak = (%+v, %v, %v)", healthy, ok, err)
	}
	if _, err := s.GetDeploySoak(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetDeploySoak(missing) = %v, want ErrNotFound", err)
	}

	// Defect upsert-by-fingerprint dedupe preserves original DefectID and FirstSeenAt.
	d1, err := s.UpsertDefect(ctx, Defect{
		DefectID: "d1", HubRepoID: "o/r", Fingerprint: "fp-a", SourceKind: "sentry",
		Severity: "p1", Status: "open", Title: "first", OccurrenceCount: 1,
		OriginEpic: "ep-1", FirstSeenAt: t0, LastSeenAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := s.UpsertDefect(ctx, Defect{
		DefectID: "d-dup", HubRepoID: "o/r", Fingerprint: "fp-a", SourceKind: "sentry",
		Severity: "p0", Status: "remediating", Title: "updated", OccurrenceCount: 2,
		OriginEpic: "ep-1", FirstSeenAt: t0.Add(time.Hour), LastSeenAt: t0.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if d2.DefectID != d1.DefectID || !d2.FirstSeenAt.Equal(t0) || d2.OccurrenceCount != 2 || d2.Severity != "p0" {
		t.Fatalf("UpsertDefect dedupe mismatch: %+v", d2)
	}
	if _, err := s.GetDefect(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetDefect(missing) = %v", err)
	}

	// Events & distinct fingerprint count.
	for i, ev := range []DefectEvent{
		{EventID: "e1", DefectID: "d1", HubRepoID: "o/r", Source: "s", SourceKind: "sentry", Fingerprint: "fp-a", Severity: "p1", OccurredAt: t0, IngestedAt: t0},
		{EventID: "e2", DefectID: "d1", HubRepoID: "o/r", Source: "s", SourceKind: "sentry", Fingerprint: "fp-a", Severity: "p1", OccurredAt: t0, IngestedAt: t0.Add(time.Minute)},
		{EventID: "e3", DefectID: "d2", HubRepoID: "o/r", Source: "s", SourceKind: "sentry", Fingerprint: "fp-b", Severity: "p2", OccurredAt: t0, IngestedAt: t0.Add(2 * time.Minute)},
	} {
		if err := s.AppendDefectEvent(ctx, ev); err != nil {
			t.Fatalf("AppendDefectEvent[%d]: %v", i, err)
		}
	}
	if n, err := s.CountDistinctFingerprintsSince(ctx, "o/r", t0.Add(30*time.Second)); err != nil || n != 2 {
		t.Fatalf("CountDistinctFingerprintsSince = (%d, %v), want 2", n, err)
	}

	// Retros & counts.
	if err := s.UpsertDefectRetro(ctx, DefectRetro{
		RetroID: "r1", DefectID: "d1", HubRepoID: "o/r", OriginEpic: "ep-1",
		EscapeStage: "spec-gap", EscapeClass: "nil-check", Summary: "s1", CreatedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountRetrosByClassOrEpic(ctx, "o/r", "nil-check", "other"); err != nil || n != 1 {
		t.Fatalf("CountRetrosByClassOrEpic = (%d, %v), want 1", n, err)
	}

	// PruneDefects removes old events and old terminal defects, keeping active ones.
	if _, err := s.UpsertDefect(ctx, Defect{
		DefectID: "d-old", HubRepoID: "o/r", Fingerprint: "fp-old", SourceKind: "sentry",
		Severity: "p3", Status: "resolved", Title: "old", FirstSeenAt: t0, LastSeenAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	pruned, err := s.PruneDefects(ctx, "o/r", t0.Add(90*time.Second))
	if err != nil || pruned < 3 {
		t.Fatalf("PruneDefects = (%d, %v), want >= 3", pruned, err)
	}
	if _, err := s.GetDefect(ctx, "d-old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected d-old to be pruned, got %v", err)
	}
	if _, err := s.GetDefect(ctx, "d1"); err != nil {
		t.Fatalf("expected active d1 to remain, got %v", err)
	}
}

func TestOpenDefectsSQLite(t *testing.T) {
	ctx := context.Background()
	st, err := OpenDefectsSQLite(ctx, filepath.Join(t.TempDir(), "defects.sqlite"))
	if err != nil {
		t.Fatalf("OpenDefectsSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := st.UpsertDefect(ctx, Defect{
		DefectID: "d1", HubRepoID: "o/r", Fingerprint: "fp1", SourceKind: "qa-probe",
		Severity: "p2", Status: "open", Title: "probe", FirstSeenAt: t0, LastSeenAt: t0,
	}); err != nil {
		t.Fatalf("UpsertDefect: %v", err)
	}
}
