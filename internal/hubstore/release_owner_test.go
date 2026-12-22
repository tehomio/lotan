package hubstore_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

func openReleaseOwnerStore(t *testing.T) hubstore.Store {
	t.Helper()
	st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestReleaseOwnerLifecycleAndGenerations(t *testing.T) {
	ctx := context.Background()
	st := openReleaseOwnerStore(t)
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	if _, err := st.GetReleaseOwner(ctx, "tehomio/lotan"); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("absent owner err = %v, want ErrNotFound", err)
	}

	// ExpectedGeneration != 0 fails when no record exists.
	gen1 := int64(1)
	if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: hubstore.RoleAdmin, OwnerName: "aaron",
		ExpectedGeneration: &gen1, Now: t0,
	}); !errors.Is(err, hubstore.ErrReleaseOwnerConflict) {
		t.Fatalf("stale expectedGeneration on absent record = %v, want ErrReleaseOwnerConflict", err)
	}

	// Take over with expectedGeneration = 0 succeeds and sets generation = 1.
	gen0 := int64(0)
	got, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: hubstore.RoleAdmin, OwnerName: "aaron", OwnerTokenID: "tok-a",
		PRs: []int{510, 505, 510}, Epics: []string{"lotan-lgw5", "lotan-lgw5"}, Note: "0.17.0 by hand",
		ExpectedGeneration: &gen0, Now: t0,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(take): %v", err)
	}
	if got.Schema != hubstore.ReleaseOwnerSchema || got.Generation != 1 || got.OwnerName != "aaron" || got.OwnerTokenID != "tok-a" {
		t.Fatalf("take = %+v", got)
	}
	if !slices.Equal(got.PRs, []int{505, 510}) || !slices.Equal(got.Epics, []string{"lotan-lgw5"}) {
		t.Fatalf("normalized lists: prs=%v epics=%v", got.PRs, got.Epics)
	}

	read, err := st.GetReleaseOwner(ctx, "tehomio/lotan")
	if err != nil {
		t.Fatalf("GetReleaseOwner: %v", err)
	}
	if read.Generation != 1 || read.Note != "0.17.0 by hand" || !read.TakenAt.Equal(t0) || !read.LastActiveAt.Equal(t0) {
		t.Fatalf("GetReleaseOwner = %+v", read)
	}

	// Stale expectedGeneration = 0 now fails without mutating.
	if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: hubstore.RoleAdmin, OwnerName: "other",
		ExpectedGeneration: &gen0, Now: t0.Add(time.Minute),
	}); !errors.Is(err, hubstore.ErrReleaseOwnerConflict) {
		t.Fatalf("stale expectedGeneration = %v, want ErrReleaseOwnerConflict", err)
	}

	// Same owner update with matching generation preserves takenAt and increments generation.
	t1 := t0.Add(5 * time.Minute)
	got2, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: hubstore.RoleAdmin, OwnerName: "aaron", OwnerTokenID: "tok-a",
		PRs: []int{510}, ExpectedGeneration: &gen1, Now: t1,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(same owner): %v", err)
	}
	if got2.Generation != 2 || !got2.TakenAt.Equal(t0) || !got2.LastActiveAt.Equal(t1) {
		t.Fatalf("same-owner update = %+v", got2)
	}

	// TouchReleaseOwner advances lastActiveAt without changing generation or takenAt.
	t2 := t0.Add(10 * time.Minute)
	if err := st.TouchReleaseOwner(ctx, "tehomio/lotan", t2); err != nil {
		t.Fatalf("TouchReleaseOwner: %v", err)
	}
	touched, err := st.GetReleaseOwner(ctx, "tehomio/lotan")
	if err != nil {
		t.Fatalf("GetReleaseOwner after touch: %v", err)
	}
	if touched.Generation != 2 || !touched.TakenAt.Equal(t0) || !touched.LastActiveAt.Equal(t2) {
		t.Fatalf("after touch = %+v", touched)
	}

	// Different owner takes over unconditionally: fresh takenAt and generation 3.
	t3 := t0.Add(20 * time.Minute)
	got3, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: hubstore.RoleAdmin, OwnerName: "bob", OwnerTokenID: "tok-b",
		Now: t3,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(other owner): %v", err)
	}
	if got3.Generation != 3 || !got3.TakenAt.Equal(t3) || !got3.LastActiveAt.Equal(t3) || got3.OwnerName != "bob" {
		t.Fatalf("other-owner takeover = %+v", got3)
	}

	// DeleteReleaseOwner returns ownership to supervisor and is idempotent.
	if err := st.DeleteReleaseOwner(ctx, "tehomio/lotan"); err != nil {
		t.Fatalf("DeleteReleaseOwner: %v", err)
	}
	if err := st.DeleteReleaseOwner(ctx, "tehomio/lotan"); err != nil {
		t.Fatalf("DeleteReleaseOwner(idempotent): %v", err)
	}
	if _, err := st.GetReleaseOwner(ctx, "tehomio/lotan"); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("after delete err = %v, want ErrNotFound", err)
	}
	if err := st.TouchReleaseOwner(ctx, "tehomio/lotan", t3); err != nil {
		t.Fatalf("TouchReleaseOwner(absent): %v", err)
	}
}

func TestReleaseOwnerCorruptRecord(t *testing.T) {
	ctx := context.Background()
	st := openReleaseOwnerStore(t)
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	if err := st.PutFlowState(ctx, hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: "tehomio/lotan",
		StateJSON: "{not-json", UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("PutFlowState: %v", err)
	}
	if _, err := st.GetReleaseOwner(ctx, "tehomio/lotan"); err == nil || errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("corrupt record err = %v, want non-ErrNotFound error", err)
	}
	// Unconditional take-over recovers from a corrupt record.
	got, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: hubstore.RoleAdmin, OwnerName: "aaron", Now: t0,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(recover): %v", err)
	}
	if got.Generation != 1 || got.OwnerName != "aaron" {
		t.Fatalf("recovered = %+v", got)
	}
}
