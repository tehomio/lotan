package releasetrain

import "strings"

// Stable refusal codes of the release-plan and readiness gates, alongside the
// codes AllowsMerge returns.
const (
	ReasonReleasePlanBlocked              = "release-plan-blocked"
	ReasonMigrationVersionCollision       = "migration-version-collision"
	ReasonRCQualificationRequired         = "rc-qualification-required"
	ReasonReleasePromoteApprovalRequired  = "release-promote-approval-required"
	trainKindSolo                         = "solo"
	statusPassed, statusWaived            = "passed", "waived"
	planStateCancelled, planStateReleased = "cancelled", "released"
)

// ActivePlanGate is the active release plan a pull request merges under. The
// caller (the hub server) builds it from hub_release_plans.
type ActivePlanGate struct {
	PlanID string
	// TrainKind is "patch", "batchable" or "solo".
	TrainKind string
	// State is the plan's lifecycle state; cancelled and released plans do not gate.
	State string
	// AllowedPRs and AllowedEpics are the plan's own items, which its train never blocks.
	AllowedPRs   []int
	AllowedEpics []string
	// RCInFlight reports a release candidate being qualified.
	RCInFlight bool
	// MigrationCollision reports an unresolved hubstore migration version collision.
	MigrationCollision bool
}

// ReadinessGate is the pre-release qualification state of a Release Please PR.
type ReadinessGate struct {
	// Required enables the gate; a nil gate or Required false does not gate.
	Required bool
	// AttestedHeadSHA and Status describe the qualification pinned to the PR's
	// head: Status "passed", or "waived" only for a valid admin waiver (see
	// releaseplan.NewReadinessGate, which sets both only for a satisfied attestation).
	AttestedHeadSHA string
	Status          string
	// PromotionRequired marks a solo plan; a major release always needs
	// promotion approval. PromotionApproved records the release-promote approval.
	PromotionRequired bool
	PromotionApproved bool
}

// isReleasePleaseClass reports whether c classifies a Release Please PR.
func isReleasePleaseClass(c Classification) bool {
	return c == ClassReleasePatch || c == ClassReleaseMinor || c == ClassReleaseMajor
}

// CheckActivePlan applies the active release plan's train guard to a
// non-Release-Please pull request of classification c with the given number and
// head ref ("epic/<id>" names an epic). It returns ok with an empty reason, or
// a refusal code.
//
// A nil, cancelled or released plan never gates. A migration collision refuses
// every such PR. While the train is solo or an RC is in flight, a capability or
// unclassifiable change outside the plan's AllowedPRs/AllowedEpics is refused
// with "release-plan-blocked"; a patch-safe change is refused only when the
// train is solo and an RC is in flight. Unknown classifications are treated as
// capabilities, matching the package's fail-closed stance.
func CheckActivePlan(g *ActivePlanGate, c Classification, prNumber int, headRef string) (bool, string) {
	if g == nil || isReleasePleaseClass(c) {
		return true, ""
	}
	switch strings.ToLower(strings.TrimSpace(g.State)) {
	case planStateCancelled, planStateReleased:
		return true, ""
	}
	if g.MigrationCollision {
		return false, ReasonMigrationVersionCollision
	}
	solo := strings.EqualFold(strings.TrimSpace(g.TrainKind), trainKindSolo)
	if planAllows(g, prNumber, headRef) {
		return true, ""
	}
	switch c {
	case ClassPatchSafe:
		if solo && g.RCInFlight {
			return false, ReasonReleasePlanBlocked
		}
	default:
		if solo || g.RCInFlight {
			return false, ReasonReleasePlanBlocked
		}
	}
	return true, ""
}

func planAllows(g *ActivePlanGate, prNumber int, headRef string) bool {
	for _, n := range g.AllowedPRs {
		if prNumber > 0 && n == prNumber {
			return true
		}
	}
	epic := epicID(headRef)
	if epic == "" {
		return false
	}
	for _, e := range g.AllowedEpics {
		if strings.EqualFold(epicID(e), epic) {
			return true
		}
	}
	return false
}

// epicID returns the epic id of an "epic/<id>" head ref or bare id, "" if none.
func epicID(ref string) string {
	ref = strings.TrimSpace(ref)
	if i := strings.Index(ref, "/"); i >= 0 {
		if !strings.EqualFold(ref[:i], "epic") {
			return ""
		}
		ref = ref[i+1:]
	}
	return strings.TrimSpace(ref)
}

// CheckReadiness applies the pre-release qualification gate to a pull request
// of classification c at headSHA. Only Release Please PRs are gated, and only
// when g is non-nil and Required. A missing, stale (different head) or
// unsatisfied attestation is refused with "rc-qualification-required"; a solo
// or major release without promotion approval with
// "release-promote-approval-required".
func CheckReadiness(g *ReadinessGate, c Classification, headSHA string) (bool, string) {
	if g == nil || !g.Required || !isReleasePleaseClass(c) {
		return true, ""
	}
	head := strings.TrimSpace(headSHA)
	attested := head != "" && strings.EqualFold(strings.TrimSpace(g.AttestedHeadSHA), head) &&
		(g.Status == statusPassed || g.Status == statusWaived)
	if !attested {
		return false, ReasonRCQualificationRequired
	}
	if (g.PromotionRequired || c == ClassReleaseMajor) && !g.PromotionApproved {
		return false, ReasonReleasePromoteApprovalRequired
	}
	return true, ""
}
