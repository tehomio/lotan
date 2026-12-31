package releasetrain

import "testing"

func TestCheckActivePlan(t *testing.T) {
	solo := &ActivePlanGate{PlanID: "p1", TrainKind: "solo", State: "active", AllowedPRs: []int{7}, AllowedEpics: []string{"lotan-1"}}
	soloRC := &ActivePlanGate{TrainKind: "solo", State: "qualifying", RCInFlight: true}
	batchRC := &ActivePlanGate{TrainKind: "batchable", State: "qualifying", RCInFlight: true}
	batch := &ActivePlanGate{TrainKind: "batchable", State: "active"}
	tests := []struct {
		name    string
		g       *ActivePlanGate
		c       Classification
		pr      int
		ref     string
		wantOK  bool
		wantWhy string
	}{
		{"nil plan allows", nil, ClassCapability, 1, "", true, ""},
		{"solo blocks foreign capability", solo, ClassCapability, 1, "feat/x", false, ReasonReleasePlanBlocked},
		{"solo blocks unclassifiable change", solo, ClassUnknown, 1, "x", false, ReasonReleasePlanBlocked},
		{"solo allows plan PR", solo, ClassCapability, 7, "feat/x", true, ""},
		{"solo allows plan epic", solo, ClassCapability, 9, "epic/LOTAN-1", true, ""},
		{"solo without RC allows patch-safe", solo, ClassPatchSafe, 1, "", true, ""},
		{"solo RC blocks foreign patch-safe", soloRC, ClassPatchSafe, 1, "", false, ReasonReleasePlanBlocked},
		{"batch RC blocks capability", batchRC, ClassCapability, 1, "", false, ReasonReleasePlanBlocked},
		{"batch RC allows patch-safe", batchRC, ClassPatchSafe, 1, "", true, ""},
		{"batch without RC allows capability", batch, ClassCapability, 1, "", true, ""},
		{"release please PRs are not plan-gated", soloRC, ClassReleaseMinor, 1, "", true, ""},
		{"collision refuses patch-safe too", &ActivePlanGate{TrainKind: "batchable", State: "active", MigrationCollision: true}, ClassPatchSafe, 1, "", false, ReasonMigrationVersionCollision},
		{"cancelled plan does not gate", &ActivePlanGate{TrainKind: "solo", State: "cancelled", MigrationCollision: true}, ClassCapability, 1, "", true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, why := CheckActivePlan(tc.g, tc.c, tc.pr, tc.ref)
			if ok != tc.wantOK || why != tc.wantWhy {
				t.Fatalf("CheckActivePlan = %v, %q, want %v, %q", ok, why, tc.wantOK, tc.wantWhy)
			}
		})
	}
}

func TestCheckReadiness(t *testing.T) {
	const sha = "ABC123"
	attested := func() *ReadinessGate {
		return &ReadinessGate{Required: true, AttestedHeadSHA: "abc123", Status: "passed"}
	}
	solo := attested()
	solo.PromotionRequired = true
	approved := attested()
	approved.PromotionRequired, approved.PromotionApproved = true, true
	stale := attested()
	stale.AttestedHeadSHA = "def456"
	failed := attested()
	failed.Status = "failed"
	tests := []struct {
		name    string
		g       *ReadinessGate
		c       Classification
		head    string
		wantWhy string
	}{
		{"nil gate", nil, ClassReleaseMinor, sha, ""},
		{"not required", &ReadinessGate{}, ClassReleaseMinor, sha, ""},
		{"ordinary PRs are not gated", &ReadinessGate{Required: true}, ClassCapability, sha, ""},
		{"no attestation", &ReadinessGate{Required: true}, ClassReleaseMinor, sha, ReasonRCQualificationRequired},
		{"attestation for another head", stale, ClassReleasePatch, sha, ReasonRCQualificationRequired},
		{"failed attestation", failed, ClassReleasePatch, sha, ReasonRCQualificationRequired},
		{"empty head never matches", &ReadinessGate{Required: true, Status: "passed"}, ClassReleasePatch, "", ReasonRCQualificationRequired},
		{"attested minor", attested(), ClassReleaseMinor, sha, ""},
		{"solo needs promotion approval", solo, ClassReleaseMinor, sha, ReasonReleasePromoteApprovalRequired},
		{"solo approved", approved, ClassReleaseMinor, sha, ""},
		{"major always needs promotion approval", attested(), ClassReleaseMajor, sha, ReasonReleasePromoteApprovalRequired},
		{"unattested solo reports qualification first", &ReadinessGate{Required: true, PromotionRequired: true}, ClassReleaseMinor, sha, ReasonRCQualificationRequired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, why := CheckReadiness(tc.g, tc.c, tc.head)
			if ok != (tc.wantWhy == "") || why != tc.wantWhy {
				t.Fatalf("CheckReadiness = %v, %q, want reason %q", ok, why, tc.wantWhy)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestCheckPlanAuthorization(t *testing.T) {
	const head, moved = "0123456789abcdef0123456789abcdef01234567", "fedcba9876543210fedcba9876543210fedcba98"
	const rpRef = "release-please--branches--main"
	plan := func(f func(a *PlanAuthorization)) *PlanAuthorization {
		a := &PlanAuthorization{
			PlanID: "plan-1", RunID: "run-1", Approved: true, ApprovedDigest: "sha256:aa", CurrentDigest: "sha256:aa",
			PRs: []int{510}, Epics: []string{"lotan-lgw5"}, FixPRs: []int{600}, FixPRHeads: map[int]string{600: head}, ReleaseStep: true,
		}
		if f != nil {
			f(a)
		}
		return a
	}
	feat := PlanPR{Number: 510, HeadRef: "feat/x", HeadSHA: head, Class: ClassCapability, ChecksState: "SUCCESS"}
	with := func(pr PlanPR, f func(*PlanPR)) PlanPR { f(&pr); return pr }
	tests := []struct {
		name     string
		a        *PlanAuthorization
		pr       PlanPR
		wantRole PlanRole
		wantWhy  string // "" means authorized
	}{
		{"nil authorization covers nothing", nil, feat, PlanRoleNone, ""},
		{"an unplanned PR is not covered", plan(nil), with(feat, func(p *PlanPR) { p.Number = 7 }), PlanRoleNone, ""},
		{"a planned capability PR is authorized", plan(nil), feat, PlanRoleItem, ""},
		{"a planned epic is authorized", plan(nil), with(feat, func(p *PlanPR) { p.Number, p.HeadRef = 9, "epic/lotan-lgw5" }), PlanRoleItem, ""},
		{"a run's fix PR is covered", plan(nil), with(feat, func(p *PlanPR) { p.Number, p.Class = 600, ClassPatchSafe }), PlanRoleFix, ""},
		{"a fix PR without a checked head refuses", plan(func(a *PlanAuthorization) { a.FixPRHeads = nil }), with(feat, func(p *PlanPR) { p.Number, p.Class = 600, ClassPatchSafe }), PlanRoleFix, ReasonFixHeadUnchecked},
		{"a fix PR whose head moved since check refuses", plan(nil), with(feat, func(p *PlanPR) { p.Number, p.Class, p.HeadSHA = 600, ClassPatchSafe, moved }), PlanRoleFix, ReasonFixHeadUnchecked},
		{"the run's minor release PR is authorized", plan(nil), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.Class = 3, rpRef, ClassReleaseMinor }), PlanRoleRelease, ""},
		{"a major release still needs its card", plan(nil), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.Class = 3, rpRef, ClassReleaseMajor }), PlanRoleRelease, ReasonMajorReleaseNeedsHuman},
		{"a release PR before the release step is not the run's", plan(func(a *PlanAuthorization) { a.ReleaseStep = false }), with(feat, func(p *PlanPR) { p.HeadRef, p.Class = rpRef, ClassReleaseMinor }), PlanRoleNone, ""},
		{"an unapproved plan authorizes nothing", plan(func(a *PlanAuthorization) { a.Approved = false }), feat, PlanRoleItem, ReasonPlanNotApproved},
		{"a changed digest voids the approval", plan(func(a *PlanAuthorization) { a.CurrentDigest = "sha256:bb" }), feat, PlanRoleItem, ReasonPlanDigestChanged},
		{"red checks refuse", plan(nil), with(feat, func(p *PlanPR) { p.ChecksState = "PENDING" }), PlanRoleItem, ReasonPlanChecksNotGreen},
		{"a required review without a verdict refuses", plan(func(a *PlanAuthorization) { a.Reviews = []CombinedReview{{PR: 510, Required: true}} }), feat, PlanRoleItem, ReasonCombinedReviewRequired},
		{"a passing review at the head authorizes", plan(func(a *PlanAuthorization) {
			a.Reviews = []CombinedReview{{PR: 510, Required: true, HeadSHA: head, Verdict: ReviewPass}}
		}), feat, PlanRoleItem, ""},
		{"a passing review of an older head refuses", plan(func(a *PlanAuthorization) {
			a.Reviews = []CombinedReview{{PR: 510, Required: true, HeadSHA: moved, Verdict: ReviewPass}}
		}), feat, PlanRoleItem, ReasonCombinedReviewRequired},
		{"a failing review at the head refuses", plan(func(a *PlanAuthorization) {
			a.Reviews = []CombinedReview{{PR: 510, Required: true, HeadSHA: head, Verdict: ReviewFail}}
		}), feat, PlanRoleItem, ReasonCombinedReviewFailed},
		{"a failing review refuses a fix PR too", plan(func(a *PlanAuthorization) {
			a.Reviews = []CombinedReview{{PR: 600, Required: true, HeadSHA: head, Verdict: ReviewFail}}
		}), with(feat, func(p *PlanPR) { p.Number, p.Class = 600, ClassPatchSafe }), PlanRoleFix, ReasonCombinedReviewFailed},
		{"a review of an older head does not block a pass at the head", plan(func(a *PlanAuthorization) {
			a.Reviews = []CombinedReview{{PR: 510, Required: true, HeadSHA: moved, Verdict: ReviewFail}, {PR: 510, Required: true, HeadSHA: head, Verdict: ReviewPass}}
		}), feat, PlanRoleItem, ""},
		{"the strictest of several reviews wins", plan(func(a *PlanAuthorization) {
			a.Reviews = []CombinedReview{{PR: 510}, {PR: 510, Required: true, HeadSHA: head, Verdict: ReviewFail}}
		}), feat, PlanRoleItem, ReasonCombinedReviewFailed},
		{"single-gate intact with matching base SHA authorizes minor release PR", plan(func(a *PlanAuthorization) {
			a.SingleGate, a.SingleGateMainSHA = true, head
		}), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.BaseSHA, p.Class = 3, rpRef, head, ClassReleaseMinor }), PlanRoleRelease, ""},
		{"single-gate still requires human for major release PR", plan(func(a *PlanAuthorization) {
			a.SingleGate, a.SingleGateMainSHA = true, head
		}), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.BaseSHA, p.Class = 3, rpRef, head, ClassReleaseMajor }), PlanRoleRelease, ReasonMajorReleaseNeedsHuman},
		{"single-gate revoked refuses release PR", plan(func(a *PlanAuthorization) {
			a.SingleGateRevokedReason = "soak failed"
		}), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.BaseSHA, p.Class = 3, rpRef, head, ClassReleaseMinor }), PlanRoleRelease, ReasonSingleGateRevoked},
		{"single-gate revoked does not block fix PR", plan(func(a *PlanAuthorization) {
			a.SingleGateRevokedReason = "soak failed"
		}), with(feat, func(p *PlanPR) { p.Number, p.Class = 600, ClassPatchSafe }), PlanRoleFix, ""},
		{"single-gate base SHA mismatch refuses release PR", plan(func(a *PlanAuthorization) {
			a.SingleGate, a.SingleGateMainSHA = true, head
		}), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.BaseSHA, p.Class = 3, rpRef, moved, ClassReleaseMinor }), PlanRoleRelease, ReasonSingleGateHeadMismatch},
		{"single-gate empty grant main SHA refuses release PR", plan(func(a *PlanAuthorization) {
			a.SingleGate, a.SingleGateMainSHA = true, ""
		}), with(feat, func(p *PlanPR) { p.Number, p.HeadRef, p.BaseSHA, p.Class = 3, rpRef, "", ClassReleaseMinor }), PlanRoleRelease, ReasonSingleGateHeadMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			role, ok, why := CheckPlanAuthorization(tc.a, tc.pr)
			if role != tc.wantRole || ok != (tc.wantWhy == "") || why != tc.wantWhy {
				t.Fatalf("CheckPlanAuthorization = %v, %v, %q; want %v, %q", role, ok, why, tc.wantRole, tc.wantWhy)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestCombinedReviewRequired(t *testing.T) {
	risky := func(f string) bool { return f == "internal/hubstore/migrations.go" }
	tests := []struct {
		name string
		in   CombinedChange
		want bool
	}{
		{"disjoint changes need no review", CombinedChange{BranchFiles: []string{"internal/a/a.go"}, BaseFiles: []string{"internal/b/b.go", "docs/x.md"}, IsRiskPath: risky}, false},
		{"a sync with conflicts needs one", CombinedChange{SyncConflicted: true}, true},
		{"both sides in one Go package need one", CombinedChange{BranchFiles: []string{"internal/a/gate.go"}, BaseFiles: []string{"./internal/a/auth_test.go"}}, true},
		{"a risk path on either side needs one", CombinedChange{BranchFiles: []string{"internal/a/a.go"}, BaseFiles: []string{"internal/hubstore/migrations.go"}, IsRiskPath: risky}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, why := CombinedReviewRequired(tc.in)
			if got != tc.want || got != (len(why) > 0) {
				t.Fatalf("CombinedReviewRequired = %v, %v; want %v", got, why, tc.want)
			}
		})
	}
}
