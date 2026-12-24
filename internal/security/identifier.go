package security

import (
	"strings"
	"unicode"

	"github.com/tehomio/lotan/internal/redact"
)

// SafeIdentifier returns s as a bounded single-line identifier fit for an
// audit row, or the redaction placeholder when s is not provably clean. It
// fails closed: it redacts s when scrubbing changes it, when it holds a
// control character, or when it looks like a credential (a token-like run, a
// password-like word or a structural secret), so a legitimate but token-like
// string such as a 32-hex ID is redacted too.
//
// Use it only for caller text the server has not matched to its own records
// or configuration; a value the server resolved is recorded verbatim.
func SafeIdentifier(s string, limit int) string {
	v := ScrubLine(s, limit)
	if v != strings.TrimSpace(s) ||
		strings.ContainsFunc(v, unicode.IsControl) ||
		hasTokenRun(v) || hasSymbolTokenRun(v) || structuralSecret(v) {
		return redact.Placeholder
	}
	return v
}
