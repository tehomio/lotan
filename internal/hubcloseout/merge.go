package hubcloseout

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// ErrMergeBlocked means the release-train gate refused a merge. A caller maps
// it to 409 Conflict; the *MergeBlockedError carries the reason.
var ErrMergeBlocked = errors.New("hubcloseout: merge blocked by the release train")

// MergeBlockedError is the gate's refusal: Reason is releasetrain.AllowsMerge's
// stable code ("release_hold", "capability_not_allowed", "unknown_classification",
// "major_release_requires_human", "unknown_mode", or a plan/readiness code:
// "release-plan-blocked", "migration-version-collision", "rc-qualification-required",
// "release-promote-approval-required") and Class the pull request's classification.
type MergeBlockedError struct {
	Reason string
	Class  releasetrain.Classification
}

func (e *MergeBlockedError) Error() string {
	return fmt.Sprintf("%s: %s (%s change)", ErrMergeBlocked.Error(), e.Reason, e.Class)
}

// Is makes errors.Is(err, ErrMergeBlocked) true.
func (e *MergeBlockedError) Is(target error) bool { return target == ErrMergeBlocked }

// MergeRequest is one pull request to merge, with the release-train inputs the
// gate needs (the caller reads Mode and ReleaseHold from hub_release_train).
type MergeRequest struct {
	Number int
	// HeadSHA is the head the pull request was reviewed at; gh merges only
	// while it still is (--match-head-commit). Required.
	HeadSHA string
	Method  supervisorforge.MergeMethod

	// Title, PRLabels, BeadType and BeadLabels classify the change
	// (releasetrain.Classify).
	Title      string
	PRLabels   []string
	BeadType   string
	BeadLabels []string
	// HeadRef is the pull request's head branch; it identifies Release Please
	// PRs (releasetrain.IsReleasePleasePR).
	HeadRef string
	// BaseRef and BaseSHA optionally identify the pull request's target branch
	// and base commit SHA (used by release-pipeline base-commit qualification
	// verification).
	BaseRef string
	BaseSHA string

	// HumanOverride marks a direct admin merge of one held pull request: only a
	// release hold blocks it. The caller enforces the admin role and
	// releasetrain.CheckMergeReadiness.
	HumanOverride bool

	// Mode is the release-train mode; ReleaseHold is the manual hold.
	Mode        releasetrain.Mode
	ReleaseHold bool
	// HoldRunID and HoldSetByHub are the hold's run-scoped exception
	// (hub_release_train.hold_run_id, and updated_by being the hub): a hold
	// the hub set for that run's failed soak still admits the run's own fix
	// and release pull requests (releasetrain.CheckHold). Zero values admit
	// nothing through a hold.
	HoldRunID    string
	HoldSetByHub bool

	// Plan is the approved release plan's authorization when release
	// control is enabled; nil applies none. A pull request it covers merges
	// on the plan's authority alone (releasetrain.CheckPlanAuthorization),
	// even in patch-only, and only then; ChecksState is the CI state at
	// HeadSHA the plan requires to be green.
	Plan        *releasetrain.PlanAuthorization
	ChecksState string

	// AcceptanceRequired marks an epic integration PR whose epic acceptance
	// gate must be satisfied for HeadSHA (acceptance.CheckMergeGate) before
	// it may merge; Acceptance is the epic's recorded acceptance state (nil
	// when none is recorded, which blocks). HumanOverride does not bypass it:
	// only a RoleAdmin waiver pinned to HeadSHA does.
	AcceptanceRequired bool
	Acceptance         *acceptance.State

	// ActivePlan is the active release plan the change merges under; nil
	// applies no plan guard. A HumanOverride bypasses it (an admin may merge a
	// held change), but never a release hold.
	ActivePlan *releasetrain.ActivePlanGate
	// ReleaseReadiness gates a Release Please PR on a head_sha-pinned RC
	// attestation and, for solo or major releases, a release-promote approval;
	// nil applies no readiness gate. HumanOverride does not bypass it: only an
	// admin waiver recorded in the attestation does.
	ReleaseReadiness *releasetrain.ReadinessGate
}

// CheckMerge applies the release-train gate to req without touching anything:
// nil when the change may merge now, else a *MergeBlockedError. A release_hold
// blocks every merge except the fix and release pull requests of the run
// whose failed soak the hub held the train for (releasetrain.CheckHold).
// A pull request an approved release plan covers (req.Plan) merges on the
// plan's authority: in any mode, but only while the plan is approved, its
// digest matches, its checks are green and any required combined-change
// review passed at HeadSHA; a major release still needs a human. Otherwise
// patch-only holds a capability or unclassifiable change until
// accepting-capabilities opens, and a major Release Please PR needs a human.
// With HumanOverride only the hold blocks the merge, except that the
// release readiness gate still applies to a Release Please PR. A non-nil
// ActivePlan then refuses a migration collision and an incompatible capability
// change (release-plan-blocked), and a non-nil ReleaseReadiness refuses an
// unattested or unapproved release (rc-qualification-required,
// release-promote-approval-required). When AcceptanceRequired, the epic acceptance gate must then also pass for HeadSHA,
// else the *acceptance.BlockedError (errors.Is acceptance.ErrAcceptanceBlocked).
func CheckMerge(req MergeRequest) error {
	class := releasetrain.ClassifyPR(releasetrain.PRInput{
		Title: req.Title, HeadRef: req.HeadRef, Labels: req.PRLabels,
		BeadType: req.BeadType, BeadLabels: req.BeadLabels,
	})
	role, planOK, planReason := releasetrain.CheckPlanAuthorization(req.Plan, releasetrain.PlanPR{
		Number: req.Number, HeadRef: req.HeadRef, Labels: req.PRLabels, HeadSHA: req.HeadSHA, BaseSHA: req.BaseSHA,
		Class: class, ChecksState: req.ChecksState,
	})
	hold := releasetrain.Hold{Active: req.ReleaseHold, RunID: req.HoldRunID, SetByHub: req.HoldSetByHub}
	// The hold admits the run's own fix and release PRs whatever the plan
	// says of them now: the plan (or, for a major release, the human
	// approval) decides the merge itself below.
	if ok, reason := releasetrain.CheckHold(hold, req.Plan.RunIDFor(role)); !ok {
		return &MergeBlockedError{Reason: reason, Class: class}
	}
	switch {
	case req.HumanOverride:
	case role != releasetrain.PlanRoleNone:
		if !planOK {
			return &MergeBlockedError{Reason: planReason, Class: class}
		}
		if ok, reason := releasetrain.CheckMigrationCollision(req.ActivePlan); !ok {
			return &MergeBlockedError{Reason: reason, Class: class}
		}
	default:
		if ok, reason := releasetrain.AllowsMerge(req.Mode, false, class); !ok {
			return &MergeBlockedError{Reason: reason, Class: class}
		}
		if ok, reason := releasetrain.CheckActivePlan(req.ActivePlan, class, req.Number, req.HeadRef); !ok {
			return &MergeBlockedError{Reason: reason, Class: class}
		}
	}
	if ok, reason := releasetrain.CheckReadiness(req.ReleaseReadiness, class, req.HeadSHA); !ok {
		return &MergeBlockedError{Reason: reason, Class: class}
	}
	if req.AcceptanceRequired {
		if err := acceptance.CheckMergeGate(req.Acceptance, req.HeadSHA); err != nil {
			return err
		}
	}
	return nil
}

// MergePR merges req's pull request through forge, run from repo's mirror, once
// CheckMerge allows it. A blocked merge never reaches gh (nor refreshes the
// mirror). The merge always carries --match-head-commit and never deletes the
// branch (supervisorforge.Client.MergePR).
func (m *Mirrors) MergePR(ctx context.Context, repo hubstore.Repo, forge supervisorforge.Client, req MergeRequest) error {
	if err := CheckMerge(req); err != nil {
		return err
	}
	method := req.Method
	if method == "" {
		method = supervisorforge.MergeSquash
	}
	return m.With(repo, func(path string, _ process.Runner) error {
		return forge.MergePR(ctx, path, req.Number, req.HeadSHA, method)
	})
}

// ChangedSides is what each side of a pull request changed since the merge
// base of its branch and its base: the input of a combined-change review
// (releasetrain.CombinedChange).
type ChangedSides struct {
	MergeBase   string
	BranchFiles []string
	BaseFiles   []string
}

// ChangedSides refreshes repo's mirror and lists the files the branch
// headRef and the base baseRef each changed since their merge base, for
// releasetrain.CombinedReviewRequired. Refs are mirror refs such as
// "origin/epic/lotan-1" or commit SHAs; an unsafe ref is refused before git
// runs.
func (m *Mirrors) ChangedSides(ctx context.Context, repo hubstore.Repo, baseRef, headRef string) (ChangedSides, error) {
	for _, ref := range []string{baseRef, headRef} {
		if err := validRef(ref); err != nil {
			return ChangedSides{}, err
		}
	}
	var out ChangedSides
	err := m.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "merge-base", baseRef, headRef}, process.Options{})
		if err != nil {
			return fmt.Errorf("merge base of %s and %s: %w", baseRef, headRef, err)
		}
		out.MergeBase = strings.TrimSpace(res.Stdout)
		diff := func(to string) ([]string, error) {
			res, err := runner.Run([]string{"git", "-C", path, "diff", "--name-only", "--no-renames", out.MergeBase, to, "--"}, process.Options{})
			if err != nil {
				return nil, fmt.Errorf("files changed on %s: %w", to, err)
			}
			var files []string
			for _, f := range strings.Split(res.Stdout, "\n") {
				if f = strings.TrimSpace(f); f != "" {
					files = append(files, f)
				}
			}
			return files, nil
		}
		if out.BranchFiles, err = diff(headRef); err != nil {
			return err
		}
		out.BaseFiles, err = diff(baseRef)
		return err
	})
	return out, err
}
