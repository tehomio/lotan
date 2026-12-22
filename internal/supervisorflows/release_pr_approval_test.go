package supervisorflows

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReleasePRApprovalIDIsDeterministicAndKeyedOnRepoNumberAndHead(t *testing.T) {
	base := ReleasePRApprovalID("tehomio/lotan", 7, "abc1234")
	if base != ReleasePRApprovalID(" Tehomio/Lotan ", 7, "ABC1234") {
		t.Errorf("id is not stable across case and whitespace")
	}
	if !strings.HasPrefix(base, "release-pr-merge-7-") {
		t.Errorf("id %q lacks the release-pr-merge-<n>- prefix", base)
	}
	for name, other := range map[string]string{
		"repo":   ReleasePRApprovalID("tehomio/other", 7, "abc1234"),
		"number": ReleasePRApprovalID("tehomio/lotan", 8, "abc1234"),
		"head":   ReleasePRApprovalID("tehomio/lotan", 7, "def5678"),
	} {
		if other == base {
			t.Errorf("changing %s did not change the id", name)
		}
	}
}

func TestParseReleasePRApprovalDetails(t *testing.T) {
	valid := ReleasePRApprovalDetails{
		Repo: "tehomio/lotan", PRNumber: 12, HeadSHA: "abc1234", MergeMethod: "squash", Component: "lotan",
		Version: "2.0.0", BumpKind: "major", URL: "https://github.com/tehomio/lotan/pull/12", Gate: ReleasePRGateMajorRelease,
	}
	with := func(edit func(d *ReleasePRApprovalDetails)) string {
		d := valid
		edit(&d)
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	tests := []struct {
		name    string
		raw     string
		wantErr string
		want    ReleasePRApprovalDetails
	}{
		{name: "valid", raw: with(func(*ReleasePRApprovalDetails) {}), want: valid},
		{name: "human policy gate, optional fields absent", raw: with(func(d *ReleasePRApprovalDetails) {
			d.Gate, d.Component, d.Version, d.BumpKind, d.URL = ReleasePRGateHumanPolicy, "", "", "", ""
		}), want: ReleasePRApprovalDetails{Repo: valid.Repo, PRNumber: 12, HeadSHA: "abc1234", MergeMethod: "squash", Gate: ReleasePRGateHumanPolicy}},
		{name: "fields are trimmed", raw: with(func(d *ReleasePRApprovalDetails) { d.Repo, d.HeadSHA = " tehomio/lotan ", " abc1234 " }), want: valid},
		{name: "wire field names", raw: `{"repo":"r/x","pr_number":3,"head_sha":"abc1234","merge_method":"merge","gate":"human-policy"}`,
			want: ReleasePRApprovalDetails{Repo: "r/x", PRNumber: 3, HeadSHA: "abc1234", MergeMethod: "merge", Gate: ReleasePRGateHumanPolicy}},
		{name: "empty", raw: "", wantErr: "JSON object"},
		{name: "not an object", raw: `["x"]`, wantErr: "JSON object"},
		{name: "malformed", raw: `{"repo":`, wantErr: "invalid release PR approval details"},
		{name: "missing repo", raw: with(func(d *ReleasePRApprovalDetails) { d.Repo = " " }), wantErr: "missing repo"},
		{name: "bad pr number", raw: with(func(d *ReleasePRApprovalDetails) { d.PRNumber = 0 }), wantErr: "pr_number"},
		{name: "missing head", raw: with(func(d *ReleasePRApprovalDetails) { d.HeadSHA = "" }), wantErr: "head_sha"},
		{name: "bad merge method", raw: with(func(d *ReleasePRApprovalDetails) { d.MergeMethod = "fast-forward" }), wantErr: "merge_method"},
		{name: "bad gate", raw: with(func(d *ReleasePRApprovalDetails) { d.Gate = "guardrail" }), wantErr: "gate"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseReleasePRApprovalDetails(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}
