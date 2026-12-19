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
