package redact

import (
	"net/netip"
	"regexp"
	"strings"
)

// PIIPlaceholder replaces every redacted PII value.
const PIIPlaceholder = "[REDACTED_PII]"

const maxJSONDepth = 8

var (
	jwtRE        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	emailRE      = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
	ssnRE        = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	e164RE       = regexp.MustCompile(`\+[1-9](?:[\s-]?\d){7,14}\b`)
	usPhoneRE    = regexp.MustCompile(`(?:\(\d{3}\)\s*|\b\d{3}[-.\s])\d{3}[-.\s]\d{4}\b`)
	cardRE       = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	cookieHdrRE  = regexp.MustCompile(`(?i)\b((?:Set-)?Cookie\s*:\s*)[^\r\n]+`)
	sessionAssRE = regexp.MustCompile(`(?i)(\b(?:[a-z0-9_-]*[-_])?(?:j|php)?sess(?:ion)?[\w-]*["']?\s*[:=]\s*["']?)[^\s"',;&]+`)
	queryParamRE = regexp.MustCompile(`(?i)((?:^|[?&])[A-Za-z0-9_-]*(?:token|key|sig)[A-Za-z0-9_-]*=)[^&\s"'#]+`)
	ipv4RE       = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6RE       = regexp.MustCompile(`(?:[0-9A-Fa-f]{0,4}:){2,7}(?:(?:\d{1,3}\.){3}\d{1,3}|[0-9A-Fa-f]{0,4})`)
)

// PII returns s with personally identifiable information replaced by
// PIIPlaceholder while preserving file:line stack frames, git SHAs, semver
// strings, timestamps, and loopback addresses (127.0.0.1, ::1).
func PII(s string) string {
	s = jwtRE.ReplaceAllString(s, PIIPlaceholder)
	s = cookieHdrRE.ReplaceAllString(s, "${1}"+PIIPlaceholder)
	s = sessionAssRE.ReplaceAllString(s, "${1}"+PIIPlaceholder)
	s = queryParamRE.ReplaceAllString(s, "${1}"+PIIPlaceholder)
	s = emailRE.ReplaceAllString(s, PIIPlaceholder)
	s = ssnRE.ReplaceAllString(s, PIIPlaceholder)
	s = e164RE.ReplaceAllString(s, PIIPlaceholder)
	s = usPhoneRE.ReplaceAllString(s, PIIPlaceholder)
	s = cardRE.ReplaceAllStringFunc(s, redactCard)
	s = replaceIPv6(s)
	s = ipv4RE.ReplaceAllStringFunc(s, redactIPv4)
	return s
}

// SecretsAndPII applies Secrets followed by PII so both credentials and
// personally identifiable information are redacted.
func SecretsAndPII(s string) string {
	return PII(Secrets(s))
}

// JSONValue recursively walks decoded JSON (map[string]any, []any, string, and
// other scalars) and applies SecretsAndPII to every string value while keeping
// map keys unchanged and without mutating the input. Input is expected to be
// the result of json.Unmarshal into any; typed containers are not walked.
//
// Recursion is capped at depth 8; any nested container beyond depth 8 is
// replaced with Placeholder (fail-closed) rather than returned unredacted.
func JSONValue(v any) any {
	return redactJSONValue(v, 0)
}

func redactJSONValue(v any, depth int) any {
	switch val := v.(type) {
	case string:
		return SecretsAndPII(val)
	case map[string]any:
		if depth >= maxJSONDepth {
			return Placeholder
		}
		out := make(map[string]any, len(val))
		for k, elem := range val {
			out[k] = redactJSONValue(elem, depth+1)
		}
		return out
	case []any:
		if depth >= maxJSONDepth {
			return Placeholder
		}
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = redactJSONValue(elem, depth+1)
		}
		return out
	default:
		return v
	}
}

func redactCard(m string) string {
	digits := make([]byte, 0, len(m))
	for i := 0; i < len(m); i++ {
		c := m[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
		}
	}
	if len(digits) < 13 || len(digits) > 19 || !luhnValid(digits) {
		return m
	}
	return PIIPlaceholder
}

func luhnValid(digits []byte) bool {
	var sum int
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return sum%10 == 0
}

func redactIPv4(m string) string {
	addr, err := netip.ParseAddr(m)
	if err != nil || !addr.Is4() || addr.IsLoopback() {
		return m
	}
	return PIIPlaceholder
}

func replaceIPv6(s string) string {
	matches := ipv6RE.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		if end-start > 1 && s[end-1] == ':' && s[end-2] != ':' {
			end--
		}
		if end < len(s) && isIPv6TrailingBoundary(s, end) {
			continue
		}
		if start+1 < end && s[start] == ':' && s[start+1] != ':' {
			start++
		} else if start > 0 && isIPv6BoundaryByte(s[start-1]) {
			continue
		}
		cand := s[start:end]
		if !hasHexDigit(cand) {
			continue
		}
		addr, err := netip.ParseAddr(cand)
		if err != nil || !addr.Is6() || addr.IsLoopback() || addr.IsUnspecified() {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(PIIPlaceholder)
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isIPv6WordByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func isIPv6BoundaryByte(c byte) bool {
	return isIPv6WordByte(c) || c == '.' || c == ':'
}

func isIPv6TrailingBoundary(s string, end int) bool {
	c := s[end]
	if isIPv6WordByte(c) {
		return true
	}
	if c == '.' || c == ':' {
		return end+1 < len(s) && isIPv6WordByte(s[end+1])
	}
	return false
}

func hasHexDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			return true
		}
	}
	return false
}
