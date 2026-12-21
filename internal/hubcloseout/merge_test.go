package hubcloseout

import (
	"errors"
	"testing"
	"time"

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
	waived, err := acceptance.ApplyWaiver(nil, sha, "alice", acceptance.RoleAdmin, "ship it", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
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
		{"admin waiver at head merges", true, &waived, sha, ""},
		{"admin waiver at other head is stale", true, &waived, stale, acceptance.ReasonStale},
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
