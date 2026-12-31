package hubsupervisor_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator claims and release pull request merges read the holds at that moment
// TestReleasePRsRunMergeRereadsAPersonsNoBeforeMerging: the run's release PR
// merges on the plan's authority only if no person said no while the pass
// read the forge. A hold, ownership or freeze that lands after the pass took
// its snapshot holds the row instead of merging it.
func TestReleasePRsRunMergeRereadsAPersonsNoBeforeMerging(t *testing.T) {
	for _, tc := range []struct {
		name   string
		no     func(t *testing.T, st hubstore.Store, plans *fakePlanSource)
		reason string
	}{
		{
			name: "a person's release_hold",
			no: func(t *testing.T, st hubstore.Store, _ *fakePlanSource) {
				if err := st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{
					HubRepoID: repoID, ReleaseHold: true, HoldReason: "stop", UpdatedBy: "aaron", UpdatedAt: rpStart,
				}); err != nil {
					t.Fatal(err)
				}
			},
			reason: "release hold is set",
		},
		{
			name: "an admin takes the release",
			no: func(t *testing.T, st hubstore.Store, _ *fakePlanSource) {
				if _, err := st.SetReleaseOwner(context.Background(), hubstore.ReleaseOwnerUpdate{
					HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: rpStart,
				}); err != nil {
					t.Fatal(err)
				}
			},
			reason: "release owned by aaron",
		},
		{
			name: "a person freezes the plan",
			no: func(_ *testing.T, _ hubstore.Store, plans *fakePlanSource) {
				plans.set(func(p *releasetrain.PlanAuthorization) { p.Approved = false })
			},
			reason: "release plan plan-1",
		},
		{
			name: "the run ends",
			no: func(_ *testing.T, _ hubstore.Store, plans *fakePlanSource) {
				plans.mu.Lock()
				plans.plan = nil
				plans.mu.Unlock()
			},
			reason: "release plan",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "0.1.1")}}
			plan := approvedPlan()
			plan.ReleaseStep, plan.Component = true, "c1"
			plans := &fakePlanSource{plan: plan}
			pol := autoPolicy()
			pol.ReleasePRMerge = "human" // only the plan's authority merges it
			m := newReleaseManager(st, f, &clock{t: rpStart}, pol)
			m.Plans = plans
			// The list runs after the pass read holds, plan and owner.
			f.onList = func() { tc.no(t, st, plans) }

			tick(t, m)
			if f.count("merge 1") != 0 {
				t.Fatalf("calls = %v, want no merge after %s", f.calls, tc.name)
			}
			if row := wantState(t, st, 1, hubstore.ReleasePRHeld); !strings.Contains(row.LastError, tc.reason) {
				t.Fatalf("held reason = %q, want %q", row.LastError, tc.reason)
			}
		})
	}
}
