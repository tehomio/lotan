package hubcloseout

import (
	"errors"
	"testing"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/releasetrain"
)

func TestCheckMerge(t *testing.T) {
	const rpRef = "release-please--branches--main"
	tests := []struct {
		name       string
		req        MergeRequest
		wantReason string // "" means allowed
		wantClass  releasetrain.Classification
	}{
		{"patch-only holds release major", MergeRequest{Title: "chore(main): release 1.0.0", HeadRef: rpRef, Mode: releasetrain.ModePatchOnly}, "major_release_requires_human", releasetrain.ClassReleaseMajor},
		{"autorelease label detects release please", MergeRequest{Title: "chore: release 2.0.0", PRLabels: []string{"autorelease: pending"}, Mode: releasetrain.ModeAcceptingCapabilities}, "major_release_requires_human", releasetrain.ClassReleaseMajor},
		{"override merges held feature in patch-only", MergeRequest{Title: "feat: add", Mode: releasetrain.ModePatchOnly, HumanOverride: true}, "", 0},
		{"override merges major release", MergeRequest{Title: "chore(main): release 1.0.0", HeadRef: rpRef, Mode: releasetrain.ModePatchOnly, HumanOverride: true}, "", 0},
		{"override still blocked by release hold", MergeRequest{Title: "feat: add", Mode: releasetrain.ModePatchOnly, ReleaseHold: true, HumanOverride: true}, "release_hold", releasetrain.ClassCapability},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckMerge(tc.req)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("CheckMerge = %v, want nil", err)
				}
				return
			}
			var blocked *MergeBlockedError
			if !errors.Is(err, ErrMergeBlocked) || !errors.As(err, &blocked) ||
				blocked.Reason != tc.wantReason || blocked.Class != tc.wantClass {
				t.Fatalf("CheckMerge = %v, want blocked %s for %v", err, tc.wantReason, tc.wantClass)
			}
		})
	}
}

func TestCheckMergeAcceptanceGate(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const stale = "fedcba9876543210fedcba9876543210fedcba98"
	passed := &acceptance.State{SchemaVersion: 1, Status: acceptance.StatusPassed, HeadSHA: sha}
	base := MergeRequest{Title: "feat: epic", HeadRef: "epic/lotan-1", HeadSHA: sha, Mode: releasetrain.ModeAcceptingCapabilities}
	tests := []struct {
		name       string
		required   bool
		state      *acceptance.State
		headSHA    string
		wantReason string // "" means allowed
	}{
		{"not required ignores missing state", false, nil, sha, ""},
		{"missing state blocks", true, nil, sha, acceptance.ReasonMissing},
		{"pass at head merges", true, passed, sha, ""},
		{"pass at other head is stale", true, passed, stale, acceptance.ReasonStale},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			req.AcceptanceRequired, req.Acceptance, req.HeadSHA = tc.required, tc.state, tc.headSHA
			err := CheckMerge(req)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("CheckMerge = %v, want nil", err)
				}
				return
			}
			var blocked *acceptance.BlockedError
			if !errors.Is(err, acceptance.ErrAcceptanceBlocked) || !errors.As(err, &blocked) || blocked.Reason != tc.wantReason {
				t.Fatalf("CheckMerge = %v, want acceptance blocked %s", err, tc.wantReason)
			}
		})
	}
}

func TestCheckMergeReleasePlanAndReadinessGates(t *testing.T) {
	const rpRef = "release-please--branches--main"
	const sha = "0123456789abcdef0123456789abcdef01234567"
	soloPlan := &releasetrain.ActivePlanGate{PlanID: "p1", TrainKind: "solo", State: "active", AllowedPRs: []int{7}}
	attested := func() *releasetrain.ReadinessGate {
		return &releasetrain.ReadinessGate{Required: true, AttestedHeadSHA: sha, Status: "passed"}
	}
	soloRelease := func(approved bool) *releasetrain.ReadinessGate {
		g := attested()
		g.PromotionRequired, g.PromotionApproved = true, approved
		return g
	}
	rpMinor := MergeRequest{Title: "chore(main): release 1.2.0", HeadRef: rpRef, HeadSHA: sha, Mode: releasetrain.ModeAcceptingCapabilities}
	feat := MergeRequest{Number: 3, Title: "feat: other", HeadSHA: sha, Mode: releasetrain.ModeAcceptingCapabilities}
	with := func(r MergeRequest, f func(*MergeRequest)) MergeRequest { f(&r); return r }
	tests := []struct {
		name       string
		req        MergeRequest
		wantReason string
		wantClass  releasetrain.Classification
	}{
		{"nil gates keep legacy behavior", feat, "", 0},
		{"solo plan refuses foreign capability PR", with(feat, func(r *MergeRequest) { r.ActivePlan = soloPlan }), "release-plan-blocked", releasetrain.ClassCapability},
		{"solo plan admits its own PR", with(feat, func(r *MergeRequest) { r.ActivePlan = soloPlan; r.Number = 7 }), "", 0},
		{"migration collision refuses the merge", with(feat, func(r *MergeRequest) {
			r.ActivePlan = &releasetrain.ActivePlanGate{TrainKind: "batchable", State: "active", MigrationCollision: true}
		}), "migration-version-collision", releasetrain.ClassCapability},
		{"override bypasses the plan guard", with(feat, func(r *MergeRequest) { r.ActivePlan = soloPlan; r.HumanOverride = true }), "", 0},
		{"override does not bypass a release hold", with(feat, func(r *MergeRequest) { r.ActivePlan = soloPlan; r.HumanOverride, r.ReleaseHold = true, true }), "release_hold", releasetrain.ClassCapability},
		{"unattested release PR is held", with(rpMinor, func(r *MergeRequest) { r.ReleaseReadiness = &releasetrain.ReadinessGate{Required: true} }), "rc-qualification-required", releasetrain.ClassReleaseMinor},
		{"attestation for a moved head is stale", with(rpMinor, func(r *MergeRequest) {
			g := attested()
			g.AttestedHeadSHA = "fedcba9876543210fedcba9876543210fedcba98"
			r.ReleaseReadiness = g
		}), "rc-qualification-required", releasetrain.ClassReleaseMinor},
		{"attested release PR merges", with(rpMinor, func(r *MergeRequest) { r.ReleaseReadiness = attested() }), "", 0},
		{"override does not bypass the readiness gate", with(rpMinor, func(r *MergeRequest) {
			r.ReleaseReadiness = &releasetrain.ReadinessGate{Required: true}
			r.HumanOverride = true
		}), "rc-qualification-required", releasetrain.ClassReleaseMinor},
		{"solo release needs promotion approval", with(rpMinor, func(r *MergeRequest) { r.ReleaseReadiness = soloRelease(false) }), "release-promote-approval-required", releasetrain.ClassReleaseMinor},
		{"approved solo release merges", with(rpMinor, func(r *MergeRequest) { r.ReleaseReadiness = soloRelease(true) }), "", 0},
		{"ordinary PR ignores readiness gate", with(feat, func(r *MergeRequest) { r.ReleaseReadiness = &releasetrain.ReadinessGate{Required: true} }), "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckMerge(tc.req)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("CheckMerge = %v, want nil", err)
				}
				return
			}
			var blocked *MergeBlockedError
			if !errors.Is(err, ErrMergeBlocked) || !errors.As(err, &blocked) ||
				blocked.Reason != tc.wantReason || blocked.Class != tc.wantClass {
				t.Fatalf("CheckMerge = %v, want blocked %s for %v", err, tc.wantReason, tc.wantClass)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release-train capability gate and PR classification
// @spec-drift-reviewed: lotan-cxpa7.14
func TestCheckMergePlanAuthorityAndRunHold(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const rpRef = "release-please--branches--main"
	plan := func() *releasetrain.PlanAuthorization {
		return &releasetrain.PlanAuthorization{
			PlanID: "plan-1", RunID: "run-1", Approved: true, ApprovedDigest: "sha256:aa", CurrentDigest: "sha256:aa",
			PRs: []int{510}, FixPRs: []int{600}, FixPRHeads: map[int]string{600: sha}, ReleaseStep: true,
		}
	}
	planned := MergeRequest{Number: 510, Title: "feat: planned", HeadSHA: sha, Mode: releasetrain.ModePatchOnly, ChecksState: "SUCCESS", Plan: plan()}
	with := func(r MergeRequest, f func(*MergeRequest)) MergeRequest { r.Plan = plan(); f(&r); return r }
	runHold := func(r *MergeRequest) { r.ReleaseHold, r.HoldRunID, r.HoldSetByHub = true, "run-1", true }
	tests := []struct {
		name       string
		req        MergeRequest
		wantReason string
	}{
		{"a planned capability PR merges in patch-only", planned, ""},
		{"another capability PR stays held", with(planned, func(r *MergeRequest) { r.Number = 7 }), "capability_not_allowed"},
		{"a new migration voids the approval", with(planned, func(r *MergeRequest) { r.Plan.CurrentDigest = "sha256:bb" }), releasetrain.ReasonPlanDigestChanged},
		{"a planned PR with pending checks waits", with(planned, func(r *MergeRequest) { r.ChecksState = "PENDING" }), releasetrain.ReasonPlanChecksNotGreen},
		{"a planned item does not pass the run's hold", with(planned, runHold), "release_hold"},
		{"the run's fix PR passes its own run's hold", with(planned, func(r *MergeRequest) { runHold(r); r.Number, r.Title = 600, "fix: soak regression" }), ""},
		{"the run's fix PR at an unchecked head is refused", with(planned, func(r *MergeRequest) {
			runHold(r)
			r.Number, r.Title, r.HeadSHA = 600, "fix: soak regression", "fedcba9876543210fedcba9876543210fedcba98"
		}), releasetrain.ReasonFixHeadUnchecked},
		{"the run's release PR passes its own run's hold", with(planned, func(r *MergeRequest) {
			runHold(r)
			r.Number, r.Title, r.HeadRef = 3, "chore(main): release 0.17.0", rpRef
		}), ""},
		{"another run's fix PR stays held", with(planned, func(r *MergeRequest) {
			runHold(r)
			r.Number, r.Title, r.HoldRunID = 600, "fix: soak regression", "run-2"
		}), "release_hold"},
		{"the run's major release PR passes its own hold only with a human", with(planned, func(r *MergeRequest) {
			runHold(r)
			r.Number, r.Title, r.HeadRef, r.HumanOverride = 3, "chore(main): release 1.0.0", rpRef, true
		}), ""},
		{"without a human the run's major release PR still needs its card", with(planned, func(r *MergeRequest) {
			runHold(r)
			r.Number, r.Title, r.HeadRef = 3, "chore(main): release 1.0.0", rpRef
		}), "major_release_requires_human"},
		{"a migration collision refuses a planned PR", with(planned, func(r *MergeRequest) {
			r.ActivePlan = &releasetrain.ActivePlanGate{TrainKind: "solo", State: "active", MigrationCollision: true}
		}), "migration-version-collision"},
		{"a person's hold refuses the run's fix PR", with(planned, func(r *MergeRequest) {
			runHold(r)
			r.Number, r.Title, r.HoldSetByHub = 600, "fix: soak regression", false
		}), "release_hold"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckMerge(tc.req)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("CheckMerge = %v, want nil", err)
				}
				return
			}
			var blocked *MergeBlockedError
			if !errors.As(err, &blocked) || blocked.Reason != tc.wantReason {
				t.Fatalf("CheckMerge = %v, want blocked %s", err, tc.wantReason)
			}
		})
	}
}
