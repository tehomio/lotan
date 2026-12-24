package hubcloseout

import (
	"context"
	"errors"
	"fmt"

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

	// HumanOverride marks a direct admin merge of one held pull request: only a
	// release hold blocks it. The caller enforces the admin role and
	// releasetrain.CheckMergeReadiness.
	HumanOverride bool

	// Mode is the release-train mode; ReleaseHold is the manual hold.
	Mode        releasetrain.Mode
	ReleaseHold bool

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
// blocks every merge; patch-only holds a capability or unclassifiable change
// until accepting-capabilities opens; a major Release Please PR needs a human.
// With HumanOverride only a release hold blocks the merge, except that the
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
	var ok bool
	var reason string
	if req.HumanOverride {
		ok, reason = releasetrain.AllowsHumanOverride(req.ReleaseHold)
	} else {
		ok, reason = releasetrain.AllowsMerge(req.Mode, req.ReleaseHold, class)
	}
	if !ok {
		return &MergeBlockedError{Reason: reason, Class: class}
	}
	if !req.HumanOverride {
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
