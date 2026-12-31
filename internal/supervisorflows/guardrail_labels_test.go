package supervisorflows

import "testing"

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// @spec-drift-reviewed: lotan-r8fj3
func TestUnattendedLabelGuardrailMatchesEitherHalfOfAGuardedLabel(t *testing.T) {
	tokens := []string{"destructive"}
	cases := []struct {
		label, want string
	}{
		{" Needs-Spec ", "carries needs-spec"},
		{"needs-human:yes", "carries needs-human"},
		{"review:needs-human", "carries needs-human"},
		{"needs-humane", ""},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			if got := UnattendedLabelGuardrail([]string{"deploy", tc.label}, tokens); got != tc.want {
				t.Fatalf("UnattendedLabelGuardrail(%q) = %q, want %q", tc.label, got, tc.want)
			}
		})
	}
}
