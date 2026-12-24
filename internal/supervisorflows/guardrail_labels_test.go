package supervisorflows

import "testing"

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
func TestUnattendedLabelGuardrailMatchesEitherHalfOfAGuardedLabel(t *testing.T) {
	tokens := []string{"destructive"}
	cases := []struct {
		label, want string
	}{
		{"needs-human", "carries needs-human"},
		{" Needs-Spec ", "carries needs-spec"},
		{"needs-human:yes", "carries needs-human"},
		{" Needs-Spec:API ", "carries needs-spec"},
		{"review:needs-human", "carries needs-human"},
		{"needs-humane", ""},
		{"deploy", ""},
		{"destructive:yes", `matches the never_unattended guardrail "destructive"`},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			if got := UnattendedLabelGuardrail([]string{"deploy", tc.label}, tokens); got != tc.want {
				t.Fatalf("UnattendedLabelGuardrail(%q) = %q, want %q", tc.label, got, tc.want)
			}
		})
	}
}
