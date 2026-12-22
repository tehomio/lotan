package supervisorflows

import (
	"strings"
	"testing"
)

func TestReleasePRApprovalIDIsDeterministicAndPinsHeadSHA(t *testing.T) {
	a := ReleasePRApprovalID("Org/Repo", 7, "ABC123")
	if a != ReleasePRApprovalID(" org/repo ", 7, "abc123") {
		t.Fatalf("id must fold case and whitespace: %q", a)
	}
	if !strings.HasPrefix(a, "release-pr-merge-7-") {
		t.Fatalf("id = %q, want release-pr-merge-7- prefix", a)
	}
	for name, other := range map[string]string{
		"head":   ReleasePRApprovalID("org/repo", 7, "def456"),
		"number": ReleasePRApprovalID("org/repo", 8, "abc123"),
		"repo":   ReleasePRApprovalID("org/other", 7, "abc123"),
	} {
		if other == a {
			t.Errorf("changing %s must change the id", name)
		}
	}
}

func TestParseReleasePRApprovalDetails(t *testing.T) {
	const ok = `{"repo":" org/repo ","pr_number":7,"head_sha":"abc123","merge_method":"squash","component":"hub","version":"1.2.0","bump_kind":"release-minor","url":"https://x/7","gate":"release-minor"}`
	d, err := ParseReleasePRApprovalDetails(ok)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if d.Repo != "org/repo" || d.PRNumber != 7 || d.HeadSHA != "abc123" || d.MergeMethod != "squash" ||
		d.Component != "hub" || d.Version != "1.2.0" || d.BumpKind != "release-minor" || d.URL != "https://x/7" || d.Gate != "release-minor" {
		t.Fatalf("unexpected details: %+v", d)
	}
	if _, err := ParseReleasePRApprovalDetails(`{"repo":"o/r","pr_number":1,"head_sha":"a","merge_method":"merge"}`); err != nil {
		t.Fatalf("optional fields must not be required: %v", err)
	}
	for name, raw := range map[string]string{
		"empty":       "",
		"not object":  "[1]",
		"bad json":    "{",
		"no repo":     `{"pr_number":1,"head_sha":"a","merge_method":"squash"}`,
		"no number":   `{"repo":"o/r","head_sha":"a","merge_method":"squash"}`,
		"zero number": `{"repo":"o/r","pr_number":0,"head_sha":"a","merge_method":"squash"}`,
		"no head":     `{"repo":"o/r","pr_number":1,"merge_method":"squash"}`,
		"no method":   `{"repo":"o/r","pr_number":1,"head_sha":"a"}`,
		"bad method":  `{"repo":"o/r","pr_number":1,"head_sha":"a","merge_method":"fast-forward"}`,
	} {
		if _, err := ParseReleasePRApprovalDetails(raw); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
