package hubsupervisor_test

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// TestReleasePipelineRandomRouteSequencesKeepInvariants drives a few
// thousand random steps of the public release routes (and the manager's
// tick, and the release of a head the merge gate admitted) with a fixed seed,
// and checks after every step: no merge or deploy without the approvals the
// plan requires at that exact head, nothing leaves frozen without a person,
// and no rollback of a release that is not the current soaking one.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One transition table for release plans and promotions
func TestReleasePipelineRandomRouteSequencesKeepInvariants(t *testing.T) {
	const sequences, steps = 12, 250
	totalMerged, totalRollbacks := 0, 0
	for seq := 0; seq < sequences; seq++ {
		merged, rollbacks := runReleaseSequence(t, rand.New(rand.NewSource(20261223+int64(seq))), steps)
		totalMerged += merged
		totalRollbacks += rollbacks
	}
	if totalMerged == 0 {
		t.Fatal("no sequence merged a release; the sequences do not exercise the merge gate")
	}
	t.Logf("%d sequences x %d steps: merged heads %d, rollbacks %d", sequences, steps, totalMerged, totalRollbacks)
}

func runReleaseSequence(t *testing.T, rng *rand.Rand, steps int) (int, int) {
	t.Helper()
	ctx := context.Background()
	r := newTableRig(t)
	heads := []string{
		strings.Repeat("1", 40), strings.Repeat("2", 40),
	}
	plans := []string{"seq-0"}
	nextPlan := 1
	roles := []caseRole{roleSupervisor, roleOwner, roleOtherAdmin}
	repo := repoID
	path := repoPath(repo)
	frozen := map[string]bool{}
	// adminPromoted records heads an admin promoted directly, per plan.
	adminPromoted := map[string]map[string]bool{}
	merged := map[string]bool{}
	soakSeq := 0

	// approvedAt reports whether a person approved promotion of plan at head.
	approvedAt := func(planID, head string) bool {
		a, err := r.st.GetApproval(ctx, releaseplan.PromoteApprovalID(repo, planID, head))
		if err == nil && a.Status == hubstore.ApprovalApproved && a.DecidedBy != "" {
			return true
		}
		return adminPromoted[planID][head]
	}
	// anyApproval reports whether some plan requiring promote approval was
	// approved by a person at head, or no live plan requires it.
	headApproved := func(head string) bool {
		all, _ := r.st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: repo})
		for _, p := range all {
			if p.RequiresPromoteApproval && approvedAt(p.PlanID, head) {
				return true
			}
		}
		return false
	}

	for step := 0; step < steps; step++ {
		recent := plans[max(0, len(plans)-2):]
		planID := recent[rng.Intn(len(recent))]
		head := heads[rng.Intn(len(heads))]
		role := roles[rng.Intn(len(roles))]
		tok := r.token(role)
		action := rng.Intn(14)
		if action == 0 && rng.Intn(3) != 0 {
			action = 11 // new plans are rarer than merge attempts
		}
		var desc string
		rollbacksBefore := r.rollbacks()
		var failedPromo *hubstore.ReleasePromotion
		var failedCurrent bool
		switch action {
		case 0:
			planID = fmt.Sprintf("seq-%d", nextPlan)
			nextPlan++
			plans = append(plans, planID)
			desc = "create " + planID
			r.post(t, tok, path+"/release-plans", fmt.Sprintf(`{"planId":%q,"title":"feat(store): x","changedFiles":["internal/hubstore/x.go"],"riskPaths":{"soloPrefixes":["internal/hubstore/"]}}`, planID))
		case 1, 2:
			status := []string{"running", "passed", "passed", "failed"}[rng.Intn(4)]
			desc = "qualification " + status + " " + head[:4]
			r.post(t, tok, path+"/release-qualifications", fmt.Sprintf(`{"planId":%q,"headSha":%q,"cycle":%d,"status":%q,"stagingStatus":"passed"}`, planID, head, 1+rng.Intn(2), status))
		case 3:
			decision := []string{"approve", "reject"}[rng.Intn(2)]
			desc = "plan card " + decision
			r.post(t, tok, "/api/v1/approvals/"+releaseplan.PlanApprovalID(repo, planID)+"/decide", `{"decision":"`+decision+`"}`)
		case 4, 5:
			decision := []string{"approve", "approve", "reject"}[rng.Intn(3)]
			desc = "promote card " + decision + " " + head[:4]
			r.post(t, tok, "/api/v1/approvals/"+releaseplan.PromoteApprovalID(repo, planID, head)+"/decide", `{"decision":"`+decision+`"}`)
		case 6:
			desc = "admin promote " + head[:4]
			if code, _ := r.post(t, tok, path+"/release-plans/"+planID+"/promote", fmt.Sprintf(`{"headSha":%q}`, head)); code == http.StatusOK {
				if adminPromoted[planID] == nil {
					adminPromoted[planID] = map[string]bool{}
				}
				adminPromoted[planID][head] = true
			}
		case 7:
			if rng.Intn(8) != 0 {
				continue // freezing is rare: a frozen plan holds every merge
			}
			desc = "freeze"
			r.post(t, tok, path+"/release-plans/"+planID+"/freeze", `{"reason":"stop"}`)
		case 8, 9:
			promos, _ := r.st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{HubRepoID: repo, Ring: hubstore.ReleaseRing1ProdSoak})
			if len(promos) == 0 {
				continue
			}
			promo := promos[rng.Intn(len(promos))]
			result := []string{"healthy", "failed"}[rng.Intn(2)]
			desc = "soak " + result + " " + promo.PromoID
			if result == "failed" {
				failedPromo = &promo
				failedCurrent = isNewestRing1(promos, promo) &&
					(promo.Status == hubstore.ReleasePromoSoaking || promo.Status == hubstore.ReleasePromoDeploying)
			}
			r.post(t, tok, path+"/release-promotions/"+promo.PromoID+"/soak-result", `{"result":"`+result+`","reason":"alert"}`)
		case 10:
			desc = "tick"
			_, _ = r.m.Tick(ctx)
		case 11:
			// The ReleasePRManager merges a Release Please PR only when the
			// merge gate admits its exact head; a deploy soak follows.
			desc = "merge " + head[:4]
			v, err := r.m.CheckReleasePR(ctx, hubstore.Repo{HubRepoID: repo, RepoName: repo}, hubsupervisor.ReleasePRCheck{HeadSHA: head}, releasetrain.ClassReleaseMinor, time.Time{})
			if err != nil || !v.Satisfied || merged[head] {
				continue
			}
			if !headApproved(head) {
				t.Fatalf("step %d (%s): merge gate admits %s without a person's promote approval at that head", step, desc, head)
			}
			merged[head] = true
			soakSeq++
			if err := r.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
				HubRepoID: repo, PRNumber: 100 + soakSeq, State: hubstore.ReleasePRReleased, HeadSHA: head, MergeSHA: head,
				Version: fmt.Sprintf("1.%d.0", soakSeq), BumpKind: hubstore.ReleasePRBumpMinor,
			}); err != nil {
				t.Fatal(err)
			}
			if err := r.st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
				SoakID: fmt.Sprintf("soak-%d", soakSeq), HubRepoID: repo, Adapter: "prod", DeploySHA: head, PreviousSHA: shaA,
				Status: "soaking", StartedAt: rpStart.Add(time.Duration(soakSeq) * time.Second), SoakEndsAt: rpStart.Add(time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
		case 12:
			if role == roleSupervisor {
				continue
			}
			desc = "take ownership"
			req, _ := http.NewRequest(http.MethodPut, r.base+path+"/release-owner", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+tok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		case 13:
			desc = "return ownership / reopen train"
			req, _ := http.NewRequest(http.MethodDelete, r.base+path+"/release-owner", nil)
			req.Header.Set("Authorization", "Bearer "+r.ownerTok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
			r.post(t, r.ownerTok, path+"/release-train/holds", `{"releaseHold":false,"deployHold":false,"reason":"resume"}`)
			r.post(t, r.ownerTok, path+"/release-train/open", `{"note":"resume"}`)
		}

		// Invariant: nothing leaves frozen without a person (and no table
		// entry leads out of frozen at all).
		all, err := r.st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: repo})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range all {
			if frozen[p.PlanID] && p.State != hubstore.ReleasePlanFrozen {
				t.Fatalf("step %d (%s): plan %s left frozen for %s", step, desc, p.PlanID, p.State)
			}
			if p.State == hubstore.ReleasePlanFrozen {
				frozen[p.PlanID] = true
			}
			// A promoting or soaking plan is promoted at a head a person approved.
			if (p.State == hubstore.ReleasePlanPromoting || p.State == hubstore.ReleasePlanSoaking) && p.RequiresPromoteApproval &&
				!approvedAt(p.PlanID, p.RCHeadSHA) {
				t.Fatalf("step %d (%s): plan %s is %s at %s without a person's approval of that head", step, desc, p.PlanID, p.State, p.RCHeadSHA)
			}
		}
		// Invariant: every deploy (Ring 1 soak) is of a head a person approved.
		promos, err := r.st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{HubRepoID: repo, Ring: hubstore.ReleaseRing1ProdSoak})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range promos {
			if !approvedAt(p.PlanID, p.CommitSHA) {
				t.Fatalf("step %d (%s): Ring 1 promotion %s deploys %s without a person's approval of that head", step, desc, p.PromoID, p.CommitSHA)
			}
		}
		// Invariant: a rollback runs only for the current soaking release.
		if got := r.rollbacks(); got != rollbacksBefore {
			if failedPromo == nil || !failedCurrent || got != rollbacksBefore+1 {
				t.Fatalf("step %d (%s): %d rollback command(s) ran for a release that is not the current soaking one", step, desc, got-rollbacksBefore)
			}
		}
	}
	return len(merged), r.rollbacks()
}

func isNewestRing1(rows []hubstore.ReleasePromotion, promo hubstore.ReleasePromotion) bool {
	newest := slices.MaxFunc(rows, func(a, b hubstore.ReleasePromotion) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.PromoID, b.PromoID)
	})
	return newest.PromoID == promo.PromoID
}
