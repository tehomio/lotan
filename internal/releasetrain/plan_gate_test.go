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
