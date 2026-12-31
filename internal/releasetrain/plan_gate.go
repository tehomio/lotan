package releasetrain

import (
	"path"
	"slices"
	"strings"
)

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

// CheckMigrationCollision refuses every merge while g, a plan that still
// gates, has an unresolved migration version collision; a plan's own
// authorization never bypasses it.
func CheckMigrationCollision(g *ActivePlanGate) (bool, string) {
	if g == nil || !g.MigrationCollision {
		return true, ""
	}
	switch strings.ToLower(strings.TrimSpace(g.State)) {
	case planStateCancelled, planStateReleased:
		return true, ""
	}
	return false, ReasonMigrationVersionCollision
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

// Refusal codes of a plan authorization (design §3 and §4).
const (
	ReasonPlanNotApproved        = "release-plan-not-approved"
	ReasonPlanDigestChanged      = "release-plan-digest-changed"
	ReasonPlanChecksNotGreen     = "release-plan-checks-not-green"
	ReasonFixHeadUnchecked       = "release-plan-fix-head-unchecked"
	ReasonCombinedReviewRequired = "combined-change-review-required"
	ReasonCombinedReviewFailed   = "combined-change-review-failed"
	ReasonMajorReleaseNeedsHuman = "major_release_requires_human"
	ReasonSingleGateRevoked      = "single-gate-revoked"
	ReasonSingleGateHeadMismatch = "single-gate-head-mismatch"
	checksGreen                  = "SUCCESS"
)

// Combined-change review verdicts.
const (
	ReviewPass = "pass"
	ReviewFail = "fail"
)

// PlanRole is how an approved release plan covers a pull request.
type PlanRole int

const (
	// PlanRoleNone: the plan does not name the pull request; the ordinary
	// release-train gate applies.
	PlanRoleNone PlanRole = iota
	// PlanRoleItem: a planned pull request or epic. The release run merges
	// it in plan order; it may merge in patch-only.
	PlanRoleItem
	// PlanRoleFix: a fix pull request filed for the run. It may pass the
	// hold its own run's failed soak set.
	PlanRoleFix
	// PlanRoleRelease: the run's Release Please pull request. The approved
	// plan replaces its release-pr-merge card unless it is a major release,
	// and it may pass its own run's hold.
	PlanRoleRelease
)

// String names the role for audits.
func (r PlanRole) String() string {
	switch r {
	case PlanRoleItem:
		return "item"
	case PlanRoleFix:
		return "fix"
	case PlanRoleRelease:
		return "release"
	}
	return "none"
}

// CombinedReview is the combined-change review state of one planned pull
// request (design §4.3): whether the merge needs one and the verdict the
// supervisor's reviewer posted, pinned to the head it reviewed.
type CombinedReview struct {
	PR       int
	Required bool
	// HeadSHA is the head the verdict was posted for; Verdict is ReviewPass
	// or ReviewFail ("" when none was posted).
	HeadSHA string
	Verdict string
}

// PlanAuthorization is what one approved release plan with release control
// enabled authorizes in a repository (design §3 merge gate). The caller (the
// hub's release controller) builds it from the run and its plan; a nil
// authorization means release control is off or no plan is approved, and
// nothing changes.
//
// A pull request the plan covers is gated by the plan alone, never by the
// patch-only mode or the active-plan train guard: it may merge only while
// the plan is approved, the approved digest still matches the plan's current
// contents, its checks are green at the head and any required combined-change
// review passed at exactly that head. A major Release Please PR still needs
// its own card. The acceptance and readiness gates of CheckMerge still apply.
type PlanAuthorization struct {
	PlanID string
	RunID  string
	// Component limits the run's release pull requests to one Release Please
	// component; "" is the repository's.
	Component string
	// Approved reports a plan approval that still stands for a run that is
	// not finished.
	Approved bool
	// ApprovedDigest is the digest the approval covers; CurrentDigest the
	// digest of the plan's contents, risk class and migrations now.
	ApprovedDigest string
	CurrentDigest  string
	// PRs and Epics are the plan's items; FixPRs the run's own fix pull
	// requests, and FixPRHeads the checked head SHA of each fix pull request.
	PRs        []int
	Epics      []string
	FixPRs     []int
	FixPRHeads map[int]string
	// ReleaseStep reports that the run has reached its release step: the
	// repository's (Component's) Release Please PR is the run's.
	ReleaseStep bool
	// Reviews are the combined-change reviews of the planned pull requests.
	Reviews []CombinedReview
	// SingleGate reports an intact single_gate plan-approval grant for this run.
	SingleGate               bool
	SingleGateMainSHA        string
	SingleGatePlanApprovalID string
	SingleGateApprovedBy     string
	// SingleGateRevokedReason is non-empty when the run's single_gate grant was
	// invalidated (RC failure, soak breach, SHA drift, digest change, or rejection).
	SingleGateRevokedReason string
}

// PlanPR is the pull request a plan authorization is checked for.
type PlanPR struct {
	Number  int
	HeadRef string
	Labels  []string
	HeadSHA string
	BaseSHA string
	Class   Classification
	// ChecksState is the CI state at HeadSHA ("SUCCESS" when green).
	ChecksState string
}

// RoleOf reports how a covers the pull request numbered prNumber with head
// ref headRef and labels: the run's release PR, one of its fix PRs, a
// planned item, or none. A nil authorization covers nothing.
func (a *PlanAuthorization) RoleOf(prNumber int, headRef string, labels []string) PlanRole {
	if a == nil {
		return PlanRoleNone
	}
	if IsReleasePleasePR(headRef, labels) {
		if a.ReleaseStep && strings.EqualFold(ReleasePleaseComponent(headRef), strings.TrimSpace(a.Component)) {
			return PlanRoleRelease
		}
		return PlanRoleNone
	}
	if prNumber > 0 && slices.Contains(a.FixPRs, prNumber) {
		return PlanRoleFix
	}
	if planAllows(&ActivePlanGate{AllowedPRs: a.PRs, AllowedEpics: a.Epics}, prNumber, headRef) {
		return PlanRoleItem
	}
	return PlanRoleNone
}

// RunIDFor is the release run that owns a pull request of role for the
// run-scoped hold exception: the run for its fix and release pull requests,
// else "" (planned items never pass a hold).
func (a *PlanAuthorization) RunIDFor(role PlanRole) string {
	if a == nil || (role != PlanRoleFix && role != PlanRoleRelease) {
		return ""
	}
	return strings.TrimSpace(a.RunID)
}

// ApprovalValid reports whether a's plan approval still stands: approved,
// with an approved digest that matches the plan's current contents. Only
// then do the plan's pull requests get prepared, unheld and conflict beads.
func (a *PlanAuthorization) ApprovalValid() bool {
	if a == nil || !a.Approved {
		return false
	}
	d := strings.TrimSpace(a.ApprovedDigest)
	return d != "" && d == strings.TrimSpace(a.CurrentDigest)
}

// CheckReview applies the combined-change review rule to pull request pr at
// head: when any review recorded for pr is required, the merge needs a
// passing verdict at exactly head and no failing verdict at head. Reviews
// of older heads neither block nor count. The reason is
// combined-change-review-failed or combined-change-review-required.
func (a *PlanAuthorization) CheckReview(pr int, head string) (bool, string) {
	if a == nil || pr <= 0 {
		return true, ""
	}
	head = strings.TrimSpace(head)
	required, passed, failed := false, false, false
	for _, r := range a.Reviews {
		if r.PR != pr {
			continue
		}
		required = required || r.Required
		if head == "" || !strings.EqualFold(strings.TrimSpace(r.HeadSHA), head) {
			continue
		}
		switch r.Verdict {
		case ReviewPass:
			passed = true
		case ReviewFail:
			failed = true
		}
	}
	switch {
	case !required:
		return true, ""
	case failed:
		return false, ReasonCombinedReviewFailed
	case !passed:
		return false, ReasonCombinedReviewRequired
	}
	return true, ""
}

// CheckPlanAuthorization applies a's merge rules to pr. role is how a covers
// pr; with PlanRoleNone ok is true and the ordinary gate decides. Otherwise
// ok is true only when the plan authorizes the merge now, else reason is a
// stable refusal code: major_release_requires_human,
// release-plan-not-approved, release-plan-digest-changed,
// release-plan-checks-not-green, combined-change-review-failed or
// combined-change-review-required.
func CheckPlanAuthorization(a *PlanAuthorization, pr PlanPR) (role PlanRole, ok bool, reason string) {
	role = a.RoleOf(pr.Number, pr.HeadRef, pr.Labels)
	if role == PlanRoleNone {
		return role, true, ""
	}
	head := strings.TrimSpace(pr.HeadSHA)
	switch {
	case role == PlanRoleRelease && pr.Class != ClassReleasePatch && pr.Class != ClassReleaseMinor:
		return role, false, ReasonMajorReleaseNeedsHuman
	case !a.Approved:
		return role, false, ReasonPlanNotApproved
	case strings.TrimSpace(a.ApprovedDigest) == "" || strings.TrimSpace(a.ApprovedDigest) != strings.TrimSpace(a.CurrentDigest):
		return role, false, ReasonPlanDigestChanged
	case role == PlanRoleRelease && strings.TrimSpace(a.SingleGateRevokedReason) != "":
		return role, false, ReasonSingleGateRevoked
	case role == PlanRoleRelease && a.SingleGate && (strings.TrimSpace(a.SingleGateMainSHA) == "" || !strings.EqualFold(strings.TrimSpace(pr.BaseSHA), strings.TrimSpace(a.SingleGateMainSHA))):
		return role, false, ReasonSingleGateHeadMismatch
	case !strings.EqualFold(strings.TrimSpace(pr.ChecksState), checksGreen) || head == "":
		return role, false, ReasonPlanChecksNotGreen
	case role == PlanRoleFix && (strings.TrimSpace(a.FixPRHeads[pr.Number]) == "" || !strings.EqualFold(strings.TrimSpace(a.FixPRHeads[pr.Number]), head)):
		return role, false, ReasonFixHeadUnchecked
	}
	if ok, why := a.CheckReview(pr.Number, head); !ok {
		return role, false, why
	}
	return role, true, ""
}

// CombinedChange is what decides whether a planned pull request needs a
// combined-change review before it merges (design §4.3).
type CombinedChange struct {
	// SyncConflicted reports that a merge of the base into the branch had
	// conflicts (a conflict fix bead was filed for it).
	SyncConflicted bool
	// BranchFiles and BaseFiles are the files each side changed since their
	// merge base.
	BranchFiles []string
	BaseFiles   []string
	// IsRiskPath reports a risk_paths file; nil matches none.
	IsRiskPath func(file string) bool
}

// CombinedReviewRequired reports whether the merge needs a passing
// combined-change review at its head, and why: the sync had conflicts, both
// sides changed the same Go package, or either side changed a risk_paths
// file. The reasons are stable and sorted by kind.
func CombinedReviewRequired(c CombinedChange) (bool, []string) {
	var why []string
	if c.SyncConflicted {
		why = append(why, "merging the base into the branch had conflicts")
	}
	branchPkgs := goPackages(c.BranchFiles)
	for _, pkg := range goPackages(c.BaseFiles) {
		if slices.Contains(branchPkgs, pkg) {
			why = append(why, "both sides changed Go package "+pkg)
		}
	}
	if c.IsRiskPath != nil {
		for _, side := range []struct {
			name  string
			files []string
		}{{"branch", c.BranchFiles}, {"base", c.BaseFiles}} {
			for _, f := range cleanPaths(side.files) {
				if c.IsRiskPath(f) {
					why = append(why, "the "+side.name+" changed risk path "+f)
					break
				}
			}
		}
	}
	return len(why) > 0, why
}

// goPackages lists, sorted and once each, the directories of the Go files in files.
func goPackages(files []string) []string {
	var out []string
	for _, f := range cleanPaths(files) {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		if dir := path.Dir(f); !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	slices.Sort(out)
	return out
}

func cleanPaths(files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		f = strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(f), "\\", "/")), "./")
		if f != "" && f != "." {
			out = append(out, f)
		}
	}
	return out
}
