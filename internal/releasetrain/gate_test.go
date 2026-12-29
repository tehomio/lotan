package releasetrain

import "testing"

func TestClassify(t *testing.T) {
	tests := []struct {
		name       string
		title      string
		prLabels   []string
		beadType   string
		beadLabels []string
		want       Classification
	}{
		{"fix is patch-safe", "fix: handle nil config", nil, "", nil, ClassPatchSafe},
		{"fix with scope", "fix(api): handle nil", nil, "task", nil, ClassPatchSafe},
		{"hotfix", "hotfix: urgent", nil, "", nil, ClassPatchSafe},
		{"chore", "chore: bump deps", nil, "", nil, ClassPatchSafe},
		{"docs", "docs: clarify setup", nil, "", nil, ClassPatchSafe},
		{"ci", "ci(actions): pin runner", nil, "", nil, ClassPatchSafe},
		{"refactor", "refactor: split file", nil, "", nil, ClassPatchSafe},
		{"test", "test: cover edge", nil, "", nil, ClassPatchSafe},
		{"build", "build: tweak flags", nil, "", nil, ClassPatchSafe},
		{"perf", "perf(db): index query", nil, "", nil, ClassPatchSafe},
		{"type is case-insensitive", "FIX: upper", nil, "", nil, ClassPatchSafe},
		{"feat is capability", "feat: add export", nil, "", nil, ClassCapability},
		{"feat with scope", "feat(cli): add flag", nil, "", nil, ClassCapability},
		{"breaking bang", "fix!: drop legacy flag", nil, "", nil, ClassCapability},
		{"breaking bang with scope", "refactor(core)!: rename", nil, "", nil, ClassCapability},
		{"feat bang", "feat!: remove api", nil, "", nil, ClassCapability},
		{"PR capability label", "fix: thing", []string{"Capability"}, "", nil, ClassCapability},
		{"PR breaking label", "chore: thing", []string{"breaking"}, "", nil, ClassCapability},
		{"PR breaking-change label", "docs: thing", []string{"BREAKING-CHANGE"}, "", nil, ClassCapability},
		{"bead capability label", "fix: thing", nil, "task", []string{"capability"}, ClassCapability},
		{"bead breaking label", "fix: thing", nil, "task", []string{"breaking"}, ClassCapability},
		{"PR feature label", "fix: thing", []string{"Feature"}, "", nil, ClassCapability},
		{"bead feature label on patch title", "fix: thing", nil, "task", []string{"feature"}, ClassCapability},
		{"bead feature type", "fix: thing", nil, "feature", nil, ClassCapability},
		{"bead feature type case-insensitive", "fix: thing", nil, "Feature", nil, ClassCapability},
		{"unrelated labels stay patch-safe", "fix: thing", []string{"bug", "patch-only"}, "bug", []string{"ops"}, ClassPatchSafe},
		{"empty title is unknown", "", nil, "", nil, ClassUnknown},
		{"no prefix is unknown", "update readme", nil, "", nil, ClassUnknown},
		{"unrecognized type is unknown", "wip: stuff", nil, "", nil, ClassUnknown},
		{"missing description is unknown", "fix:", nil, "", nil, ClassUnknown},
		{"blank description is unknown", "fix:   ", nil, "", nil, ClassUnknown},
		{"missing space after colon is unknown", "fix:thing", nil, "", nil, ClassUnknown},
		{"multiple spaces after colon are accepted", "fix:  thing", nil, "", nil, ClassPatchSafe},
		{"unrecognized type with bang is unknown", "wip!: stuff", nil, "", nil, ClassUnknown},
		{"patch-only label cannot rescue unknown title", "update readme", []string{"patch-only"}, "bug", nil, ClassUnknown},
		{"bug bead cannot rescue unknown title", "stuff", nil, "bug", nil, ClassUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.title, tc.prLabels, tc.beadType, tc.beadLabels)
			if got != tc.want {
				t.Fatalf("Classify(%q) = %v, want %v", tc.title, got, tc.want)
			}
		})
	}
}

func TestClassificationStringAndZeroValue(t *testing.T) {
	var zero Classification
	if zero != ClassUnknown {
		t.Fatalf("zero value = %v, want ClassUnknown", zero)
	}
	tests := map[Classification]string{
		ClassPatchSafe:  "patch-safe",
		ClassCapability: "capability",
		ClassUnknown:    "unknown",

		ClassReleasePatch: "release-patch",
		ClassReleaseMinor: "release-minor",
		ClassReleaseMajor: "release-major",
	}
	for c, want := range tests {
		if got := c.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", c, got, want)
		}
	}
}

func TestIsMajorMinorZeroTag(t *testing.T) {
	tests := []struct {
		tag  string
		want bool
	}{
		{"v1.2.0", true},
		{"1.2.0", true},
		{"shachar/v1.2.0", true},
		{"release/team/v10.0.0", true},
		{"v0.0.0", true},
		{"v1.2.1", false},
		{"v1.0.10", false},
		{"shachar/v1.2.3", false},
		{"v1.2.0-rc.1", false},
		{"v1.2.0+meta", false},
		{"v01.2.0", false},
		{"v1.02.0", false},
		{"v1.2", false},
		{"v1.2.0.0", false},
		{"", false},
		{"latest", false},
		{"v1.x.0", false},
	}
	for _, tc := range tests {
		t.Run(tc.tag, func(t *testing.T) {
			if got := IsMajorMinorZeroTag(tc.tag); got != tc.want {
				t.Fatalf("IsMajorMinorZeroTag(%q) = %v, want %v", tc.tag, got, tc.want)
			}
		})
	}
}

func TestAllowsMerge(t *testing.T) {
	tests := []struct {
		name        string
		mode        Mode
		releaseHold bool
		class       Classification
		wantOK      bool
		wantReason  string
	}{
		{"accepting patch-safe", ModeAcceptingCapabilities, false, ClassPatchSafe, true, ""},
		{"accepting capability", ModeAcceptingCapabilities, false, ClassCapability, true, ""},
		{"accepting unknown allowed", ModeAcceptingCapabilities, false, ClassUnknown, true, ""},
		{"accepting out-of-range blocked", ModeAcceptingCapabilities, false, Classification(99), false, "unknown_classification"},
		{"patch-only patch-safe", ModePatchOnly, false, ClassPatchSafe, true, ""},
		{"patch-only capability blocked", ModePatchOnly, false, ClassCapability, false, "capability_not_allowed"},
		{"patch-only unknown held", ModePatchOnly, false, ClassUnknown, false, "unknown_classification"},
		{"patch-only out-of-range blocked", ModePatchOnly, false, Classification(99), false, "unknown_classification"},
		{"release hold blocks patch-safe", ModeAcceptingCapabilities, true, ClassPatchSafe, false, "release_hold"},
		{"release hold blocks capability", ModeAcceptingCapabilities, true, ClassCapability, false, "release_hold"},
		{"release hold blocks patch-only patch-safe", ModePatchOnly, true, ClassPatchSafe, false, "release_hold"},
		{"accepting release patch", ModeAcceptingCapabilities, false, ClassReleasePatch, true, ""},
		{"patch-only release patch", ModePatchOnly, false, ClassReleasePatch, true, ""},
		{"patch-only release minor", ModePatchOnly, false, ClassReleaseMinor, true, ""},
		{"accepting release minor", ModeAcceptingCapabilities, false, ClassReleaseMinor, true, ""},
		{"patch-only release major needs human", ModePatchOnly, false, ClassReleaseMajor, false, "major_release_requires_human"},
		{"accepting release major needs human", ModeAcceptingCapabilities, false, ClassReleaseMajor, false, "major_release_requires_human"},
		{"unknown mode fails closed", Mode("bogus"), false, ClassPatchSafe, false, "unknown_mode"},
		{"empty mode fails closed", Mode(""), false, ClassCapability, false, "unknown_mode"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, reason := AllowsMerge(tc.mode, tc.releaseHold, tc.class)
			if ok != tc.wantOK || reason != tc.wantReason {
				t.Fatalf("AllowsMerge(%q, %v, %v) = (%v, %q), want (%v, %q)",
					tc.mode, tc.releaseHold, tc.class, ok, reason, tc.wantOK, tc.wantReason)
			}
		})
	}
}

func TestClassifyPRReleasePlease(t *testing.T) {
	const rpRef = "release-please--branches--main"
	tests := []struct {
		name    string
		title   string
		headRef string
		labels  []string
		want    Classification
	}{
		{"minor 0.14.0", "chore(main): release 0.14.0", rpRef, nil, ClassReleaseMinor},
		{"patch 0.14.1", "chore(main): release 0.14.1", rpRef, nil, ClassReleasePatch},
		{"major 1.0.0", "chore(main): release 1.0.0", rpRef, nil, ClassReleaseMajor},
		{"patch 1.0.1", "chore(main): release 1.0.1", rpRef, nil, ClassReleasePatch},
		{"minor 1.1.0", "chore(main): release 1.1.0", rpRef, nil, ClassReleaseMinor},
		{"package scoped", "chore(main): release lotan 0.14.1", rpRef, nil, ClassReleasePatch},
		{"v prefix", "chore: release v0.14.1", rpRef, nil, ClassReleasePatch},
		{"unparseable fails closed", "chore: release next", rpRef, nil, ClassReleaseMajor},
		{"multiple versions fail closed", "release a 0.14.1 and b 0.15.0", rpRef, nil, ClassReleaseMajor},
		{"same version repeated is one version", "release 0.14.1 (v0.14.1)", rpRef, nil, ClassReleasePatch},
		{"0.0.0 fails closed", "chore: release 0.0.0", rpRef, nil, ClassReleaseMajor},
		{"prerelease patch fails closed", "chore: release 0.14.1-rc.1", rpRef, nil, ClassReleaseMajor},
		{"autorelease pending label", "chore: release 0.14.1", "feature-x", []string{"Autorelease: Pending"}, ClassReleasePatch},
		{"autorelease tagged label major", "chore: release 3.0.0", "", []string{"autorelease: tagged"}, ClassReleaseMajor},
		{"non-release-please keeps conventional rules", "chore: release 0.14.1", "feature-x", nil, ClassPatchSafe},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyPR(PRInput{Title: tc.title, HeadRef: tc.headRef, Labels: tc.labels})
			if got != tc.want {
				t.Fatalf("ClassifyPR(%q, %q, %v) = %v, want %v", tc.title, tc.headRef, tc.labels, got, tc.want)
			}
		})
	}
}

func TestCheckMergeReadiness(t *testing.T) {
	tests := []struct {
		name                     string
		draft                    bool
		checks, mergeable, state string
		wantReady                bool
		wantCode                 string
	}{
		{"clean", false, "SUCCESS", "MERGEABLE", "CLEAN", true, ""},
		{"unstable but mergeable", false, "SUCCESS", "MERGEABLE", "UNSTABLE", true, ""},
		{"draft first", true, "FAILURE", "CONFLICTING", "DIRTY", false, "pr-draft"},
		{"failing", false, "FAILURE", "MERGEABLE", "CLEAN", false, "ci-failing"},
		{"pending", false, "PENDING", "MERGEABLE", "CLEAN", false, "ci-pending"},
		{"unknown checks", false, "", "MERGEABLE", "CLEAN", false, "ci-unknown"},
		{"conflicting", false, "SUCCESS", "CONFLICTING", "CLEAN", false, "pr-conflicting"},
		{"dirty", false, "SUCCESS", "MERGEABLE", "DIRTY", false, "pr-conflicting"},
		{"behind", false, "SUCCESS", "MERGEABLE", "BEHIND", true, ""},
		{"mergeability unknown", false, "SUCCESS", "UNKNOWN", "CLEAN", false, "pr-mergeability-unknown"},
		{"blocked", false, "SUCCESS", "MERGEABLE", "BLOCKED", false, "pr-blocked"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ready, code, reason := CheckMergeReadiness(tc.draft, tc.checks, tc.mergeable, tc.state)
			if ready != tc.wantReady || code != tc.wantCode || (ready == (reason != "")) {
				t.Fatalf("CheckMergeReadiness = (%v, %q, %q), want ready=%v code=%q with a reason iff not ready",
					ready, code, reason, tc.wantReady, tc.wantCode)
			}
		})
	}
}

func TestCheckMergeReadinessWithOptionsAllowNoChecks(t *testing.T) {
	tests := []struct {
		name                     string
		draft                    bool
		checks, mergeable, state string
		allowNoChecks            bool
		wantReady                bool
		wantCode                 string
	}{
		{"empty checks allowed", false, "", "MERGEABLE", "CLEAN", true, true, ""},
		{"unknown checks allowed", false, "unknown", "MERGEABLE", "CLEAN", true, true, ""},
		{"behind with empty checks allowed", false, "", "MERGEABLE", "BEHIND", true, true, ""},
		{"unrecognized checks still refused", false, "WEIRD", "MERGEABLE", "CLEAN", true, false, "ci-unknown"},
		{"failing still refused", false, "FAILURE", "MERGEABLE", "CLEAN", true, false, "ci-failing"},
		{"pending still refused", false, "PENDING", "MERGEABLE", "CLEAN", true, false, "ci-pending"},
		{"draft still refused", true, "", "MERGEABLE", "CLEAN", true, false, "pr-draft"},
		{"post-CI gate still refused", false, "", "MERGEABLE", "BLOCKED", true, false, "pr-blocked"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ready, code, _ := CheckMergeReadinessWithOptions(tc.draft, tc.checks, tc.mergeable, tc.state, tc.allowNoChecks)
			if ready != tc.wantReady || code != tc.wantCode {
				t.Fatalf("got (%v, %q), want ready=%v code=%q", ready, code, tc.wantReady, tc.wantCode)
			}
		})
	}
}

func TestReleasePleaseComponent(t *testing.T) {
	tests := map[string]string{
		"release-please--branches--main--components--lotan":     "lotan",
		"release-please--branches--main--components--sub/pkg":   "sub/pkg",
		"  release-please--branches--epic/x--components--hub  ": "hub",
		"release-please--branches--main":                        "",
		"release-please--branches--main--components--":          "",
		"feature--components--lotan":                            "",
		"":                                                      "",
	}
	for ref, want := range tests {
		if got := ReleasePleaseComponent(ref); got != want {
			t.Errorf("ReleasePleaseComponent(%q) = %q, want %q", ref, got, want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// @spec-drift-reviewed: lotan-cxpa7.19
func TestCheckHoldRunScopedException(t *testing.T) {
	tests := []struct {
		name  string
		hold  Hold
		runID string
		want  bool
	}{
		{"no hold admits everything", NewHold(false, "run-1", "aaron", "lotan-server"), "", true},
		{"a hold refuses an ordinary PR", NewHold(true, "run-1", "lotan-server", "lotan-server"), "", false},
		{"the hub's run hold admits its own run", NewHold(true, "run-1", "lotan-server", "lotan-server"), "run-1", true},
		{"the hub's run hold refuses another run", NewHold(true, "run-1", "lotan-server", "lotan-server"), "run-2", false},
		{"a person's hold has no exception", NewHold(true, "", "aaron", "lotan-server"), "run-1", false},
		{"a stale run id under a person's hold has no exception", NewHold(true, "run-1", "aaron", "lotan-server"), "run-1", false},
		{"a blank writer is never the hub", NewHold(true, "run-1", " ", "", "lotan-server"), "run-1", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, why := CheckHold(tc.hold, tc.runID)
			if ok != tc.want || (!ok && why != "release_hold") {
				t.Fatalf("CheckHold = %v, %q; want %v", ok, why, tc.want)
			}
		})
	}
}
