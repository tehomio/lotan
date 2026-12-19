package hubcloseout

import (
	"context"
	"errors"
	"fmt"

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
// "unknown_mode") and Class the pull request's classification.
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

	// Mode is the release-train mode; ReleaseHold is the manual hold.
	Mode        releasetrain.Mode
	ReleaseHold bool
}

// CheckMerge applies the release-train gate to req without touching anything:
// nil when the change may merge now, else a *MergeBlockedError. A release_hold
// blocks every merge; patch-only holds a capability or unclassifiable change
// until accepting-capabilities opens.
func CheckMerge(req MergeRequest) error {
	class := releasetrain.Classify(req.Title, req.PRLabels, req.BeadType, req.BeadLabels)
	if ok, reason := releasetrain.AllowsMerge(req.Mode, req.ReleaseHold, class); !ok {
		return &MergeBlockedError{Reason: reason, Class: class}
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
