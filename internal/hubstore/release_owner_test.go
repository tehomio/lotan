package hubstore

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func testReleaseOwnerGenerations(t *testing.T, st Store) {
	ctx := context.Background()
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	if _, err := st.GetReleaseOwner(ctx, "tehomio/lotan"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent owner err = %v, want ErrNotFound", err)
	}

	// ExpectedGeneration != 0 fails when no record exists.
	gen1 := int64(1)
	if _, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "aaron",
		ExpectedGeneration: &gen1, Now: start,
	}); !errors.Is(err, ErrReleaseOwnerConflict) {
		t.Fatalf("stale expectedGeneration on absent record = %v, want ErrReleaseOwnerConflict", err)
	}

	// Take over with expectedGeneration = 0 succeeds and sets generation = 1.
	gen0 := int64(0)
	got, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "aaron", OwnerTokenID: "tok-a",
		PRs: []int{510, 505, 510}, Epics: []string{"lotan-lgw5", "lotan-lgw5"}, Note: "0.17.0 by hand",
		ExpectedGeneration: &gen0, Now: start,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(take): %v", err)
	}
	if got.Schema != ReleaseOwnerSchema || got.Generation != 1 || got.OwnerName != "aaron" || got.OwnerTokenID != "tok-a" {
		t.Fatalf("take = %+v", got)
	}
	if !slices.Equal(got.PRs, []int{505, 510}) || !slices.Equal(got.Epics, []string{"lotan-lgw5"}) {
		t.Fatalf("normalized lists: prs=%v epics=%v", got.PRs, got.Epics)
	}

	read, err := st.GetReleaseOwner(ctx, "tehomio/lotan")
	if err != nil {
		t.Fatalf("GetReleaseOwner: %v", err)
	}
	if read.Generation != 1 || read.Note != "0.17.0 by hand" || !read.TakenAt.Equal(start) || !read.LastActiveAt.Equal(start) {
		t.Fatalf("GetReleaseOwner = %+v", read)
	}

	// Stale expectedGeneration = 0 now fails without mutating.
	if _, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "other",
		ExpectedGeneration: &gen0, Now: start.Add(time.Minute),
	}); !errors.Is(err, ErrReleaseOwnerConflict) {
		t.Fatalf("stale expectedGeneration = %v, want ErrReleaseOwnerConflict", err)
	}

	// Same owner update with matching generation preserves takenAt and increments generation.
	t1 := start.Add(5 * time.Minute)
	got2, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "aaron", OwnerTokenID: "tok-a",
		PRs: []int{510}, ExpectedGeneration: &gen1, Now: t1,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(same owner): %v", err)
	}
	if got2.Generation != 2 || !got2.TakenAt.Equal(start) || !got2.LastActiveAt.Equal(t1) {
		t.Fatalf("same-owner update = %+v", got2)
	}

	// TouchReleaseOwner advances lastActiveAt without changing generation or takenAt.
	t2 := start.Add(10 * time.Minute)
	if err := st.TouchReleaseOwner(ctx, "tehomio/lotan", t2); err != nil {
		t.Fatalf("TouchReleaseOwner: %v", err)
	}
	touched, err := st.GetReleaseOwner(ctx, "tehomio/lotan")
	if err != nil {
		t.Fatalf("GetReleaseOwner after touch: %v", err)
	}
	if touched.Generation != 2 || !touched.TakenAt.Equal(start) || !touched.LastActiveAt.Equal(t2) {
		t.Fatalf("after touch = %+v", touched)
	}

	// Different owner takes over unconditionally: fresh takenAt and generation 3.
	t3 := start.Add(20 * time.Minute)
	got3, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "bob", OwnerTokenID: "tok-b",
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
	if _, err := st.GetReleaseOwner(ctx, "tehomio/lotan"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete err = %v, want ErrNotFound", err)
	}
	if err := st.TouchReleaseOwner(ctx, "tehomio/lotan", t3); err != nil {
		t.Fatalf("TouchReleaseOwner(absent): %v", err)
	}
}

func testReleaseOwnerGenerationMonotonic(t *testing.T, st Store) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	take := func(repo string, expected *int64) (ReleaseOwner, error) {
		return st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
			HubRepoID: repo, OwnerRole: RoleAdmin, OwnerName: "aaron", ExpectedGeneration: expected, Now: now,
		})
	}

	// A generation is never reused after the owner record is deleted.
	first, err := take("tehomio/mono", nil)
	if err != nil || first.Generation != 1 {
		t.Fatalf("first take = %+v, %v", first, err)
	}
	if err := st.DeleteReleaseOwner(ctx, "tehomio/mono"); err != nil {
		t.Fatalf("DeleteReleaseOwner: %v", err)
	}
	second, err := take("tehomio/mono", nil)
	if err != nil || second.Generation != 2 {
		t.Fatalf("take after delete = %+v, %v", second, err)
	}
	stale := int64(1)
	if _, err := take("tehomio/mono", &stale); !errors.Is(err, ErrReleaseOwnerConflict) {
		t.Fatalf("stale expectedGeneration after delete = %v, want ErrReleaseOwnerConflict", err)
	}

	// Repairing a corrupt record keeps its readable generation as a floor.
	if err := st.PutFlowState(ctx, FlowState{
		FlowName: ReleaseOwnerFlowName, StateKey: "tehomio/mono",
		StateJSON: `{"generation":7,"ownerRole":42}`, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutFlowState: %v", err)
	}
	repaired, err := take("tehomio/mono", nil)
	if err != nil || repaired.Generation != 8 {
		t.Fatalf("repair = %+v, %v; want generation 8", repaired, err)
	}

	// Deleting a corrupt record also records its readable generation.
	if err := st.PutFlowState(ctx, FlowState{
		FlowName: ReleaseOwnerFlowName, StateKey: "tehomio/mono",
		StateJSON: `{"generation":20,"schema":"bogus"}`, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutFlowState: %v", err)
	}
	if err := st.DeleteReleaseOwner(ctx, "tehomio/mono"); err != nil {
		t.Fatalf("DeleteReleaseOwner(corrupt): %v", err)
	}
	retaken, err := take("tehomio/mono", nil)
	if err != nil || retaken.Generation != 21 {
		t.Fatalf("take after corrupt delete = %+v, %v; want generation 21", retaken, err)
	}
}

func testReleaseOwnerCorruptRecord(t *testing.T, st Store) {
	ctx := context.Background()
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	if err := st.PutFlowState(ctx, FlowState{
		FlowName: ReleaseOwnerFlowName, StateKey: "tehomio/lotan",
		StateJSON: "{not-json", UpdatedAt: start,
	}); err != nil {
		t.Fatalf("PutFlowState: %v", err)
	}
	if _, err := st.GetReleaseOwner(ctx, "tehomio/lotan"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("corrupt record err = %v, want non-ErrNotFound error", err)
	}
	// Unconditional take-over recovers from a corrupt record.
	got, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
		HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "aaron", Now: start,
	})
	if err != nil {
		t.Fatalf("SetReleaseOwner(recover): %v", err)
	}
	if got.Generation != 1 || got.OwnerName != "aaron" {
		t.Fatalf("recovered = %+v", got)
	}
}

// testReleaseOwnerSubject stores an OIDC owner's subject and treats a new
// subject under the same name as a different owner.
func testReleaseOwnerSubject(t *testing.T, st Store) {
	ctx := context.Background()
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	take := func(subject string, now time.Time) ReleaseOwner {
		t.Helper()
		rec, err := st.SetReleaseOwner(ctx, ReleaseOwnerUpdate{
			HubRepoID: "tehomio/lotan", OwnerRole: RoleAdmin, OwnerName: "oidc:boss", OwnerSubject: subject, Now: now,
		})
		if err != nil {
			t.Fatalf("SetReleaseOwner(%s): %v", subject, err)
		}
		return rec
	}
	take("sub-boss", start)
	read, err := st.GetReleaseOwner(ctx, "tehomio/lotan")
	if err != nil || read.OwnerSubject != "sub-boss" {
		t.Fatalf("GetReleaseOwner = %+v, %v; want ownerSubject sub-boss", read, err)
	}
	if same := take("sub-boss", start.Add(time.Minute)); !same.TakenAt.Equal(start) {
		t.Fatalf("same subject update takenAt = %v, want %v", same.TakenAt, start)
	}
	later := start.Add(2 * time.Minute)
	if other := take("sub-namesake", later); other.OwnerSubject != "sub-namesake" || !other.TakenAt.Equal(later) {
		t.Fatalf("namesake takeover = %+v, want a fresh takenAt %v", other, later)
	}
}
