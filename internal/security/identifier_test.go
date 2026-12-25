package security

import "testing"

func TestSafeIdentifierKeepsPlainNamesAndRedactsCredentialShapes(t *testing.T) {
	for _, keep := range []string{"qa/alpha", "rotate-github"} {
		if got := SafeIdentifier(keep, 128); got != keep {
			t.Errorf("SafeIdentifier(%q) = %q, want it unchanged", keep, got)
		}
	}
	for _, in := range []string{
		"ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789",
		"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"Xk9!mQ2$vL7#pR4@zW",
		"0123456789abcdef0123456789abcdef",
		"a\x1bb",
		"two\nlines",
	} {
		if got := SafeIdentifier(in, 128); got != "[REDACTED]" {
			t.Errorf("SafeIdentifier(%q) = %q, want [REDACTED]", in, got)
		}
	}
}
