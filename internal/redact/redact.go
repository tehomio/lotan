// Package redact blanks credentials out of free text before it is stored or
// shown: URL userinfo, Bearer tokens, token/secret/password/api_key
// assignments, PEM private-key blocks and well-known token prefixes.
package redact

import "regexp"

// Placeholder replaces every redacted value.
const Placeholder = "[REDACTED]"

var (
	pemRE      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`)
	userinfoRE = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s@]*@`)
	bearerRE   = regexp.MustCompile(`(?i)(bearer\s+)\S+`)
	assignRE   = regexp.MustCompile(`(?i)((?:token|secret|password|passwd|api[_-]?key)["']?\s*[:=]\s*["']?)[^\s"',;]+`)
	prefixRE   = regexp.MustCompile(`\b(?:(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]{8,}|hvs\.[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{8,}|AKIA[0-9A-Z]{16})`)
)

// Secrets returns s with every credential it recognises replaced by
// Placeholder; the surrounding text (a URL scheme, "Bearer ", "token=") is
// kept so the reader still sees what was there.
func Secrets(s string) string {
	s = pemRE.ReplaceAllString(s, Placeholder)
	s = userinfoRE.ReplaceAllString(s, "${1}"+Placeholder+"@")
	s = bearerRE.ReplaceAllString(s, "${1}"+Placeholder)
	s = assignRE.ReplaceAllString(s, "${1}"+Placeholder)
	return prefixRE.ReplaceAllString(s, Placeholder)
}
