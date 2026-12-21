package hubcloseout

import (
	"errors"
	"testing"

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
		{"patch-only merges release patch", MergeRequest{Title: "chore(main): release 0.14.1", HeadRef: rpRef, Mode: releasetrain.ModePatchOnly}, "", releasetrain.ClassReleasePatch},
		{"patch-only merges release minor", MergeRequest{Title: "chore(main): release 0.14.0", HeadRef: rpRef, Mode: releasetrain.ModePatchOnly}, "", releasetrain.ClassReleaseMinor},
		{"patch-only holds release major", MergeRequest{Title: "chore(main): release 1.0.0", HeadRef: rpRef, Mode: releasetrain.ModePatchOnly}, "major_release_requires_human", releasetrain.ClassReleaseMajor},
		{"accepting still holds release major", MergeRequest{Title: "chore(main): release 1.0.0", HeadRef: rpRef, Mode: releasetrain.ModeAcceptingCapabilities}, "major_release_requires_human", releasetrain.ClassReleaseMajor},
		{"autorelease label detects release please", MergeRequest{Title: "chore: release 2.0.0", PRLabels: []string{"autorelease: pending"}, Mode: releasetrain.ModeAcceptingCapabilities}, "major_release_requires_human", releasetrain.ClassReleaseMajor},
		{"patch-only holds feature", MergeRequest{Title: "feat: add", Mode: releasetrain.ModePatchOnly}, "capability_not_allowed", releasetrain.ClassCapability},
		{"override merges held feature in patch-only", MergeRequest{Title: "feat: add", Mode: releasetrain.ModePatchOnly, HumanOverride: true}, "", releasetrain.ClassCapability},
		{"override merges major release", MergeRequest{Title: "chore(main): release 1.0.0", HeadRef: rpRef, Mode: releasetrain.ModePatchOnly, HumanOverride: true}, "", releasetrain.ClassReleaseMajor},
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
