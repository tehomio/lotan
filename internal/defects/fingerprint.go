package defects

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	uuidRE      = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	hexAddrRE   = regexp.MustCompile(`(?i)\b0x[0-9a-f]+\b`)
	longHexRE   = regexp.MustCompile(`(?i)\b[0-9a-f]{8,}\b`)
	digitsRE    = regexp.MustCompile(`\d+`)
	frameLineRE = regexp.MustCompile(`:\d+(?::\d+)?`)
	spaceRE     = regexp.MustCompile(`\s+`)
)

// Fingerprint returns the deterministic 16-hex defect key of e. It hashes only
// stable identity: source kind, service, error class and the top frame with
// line numbers and addresses removed; when neither error class nor top frame is
// known it falls back to the title with ids, hex and numbers collapsed.
// Severity, state, timestamps, deploy SHA, message and environment never
// participate, so every recurrence of the same defect maps to one key.
func Fingerprint(e Event) string {
	parts := []string{
		string(e.SourceKind),
		normalizeIdentity(e.Service),
		normalizeIdentity(e.ErrorClass),
		normalizeFrame(e.TopFrame),
	}
	if e.ErrorClass == "" && e.TopFrame == "" {
		parts = append(parts, normalizeTitle(e.Title))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:16]
}

// FingerprintLabel returns the bead label defect-fp:<fp>.
func FingerprintLabel(fp string) string { return LabelFingerprintPrefix + fp }

// FingerprintFromLabel extracts the fingerprint from a defect-fp:<fp> label.
func FingerprintFromLabel(label string) (string, bool) {
	fp, ok := strings.CutPrefix(label, LabelFingerprintPrefix)
	if !ok || !ValidFingerprint(fp) {
		return "", false
	}
	return fp, true
}

func normalizeIdentity(s string) string {
	return spaceRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), " ")
}

func normalizeFrame(s string) string {
	s = hexAddrRE.ReplaceAllString(s, "")
	s = frameLineRE.ReplaceAllString(s, "")
	return spaceRE.ReplaceAllString(strings.TrimSpace(s), " ")
}

func normalizeTitle(s string) string {
	s = strings.ToLower(s)
	s = uuidRE.ReplaceAllString(s, "<id>")
	s = hexAddrRE.ReplaceAllString(s, "<hex>")
	s = longHexRE.ReplaceAllString(s, "<hex>")
	s = digitsRE.ReplaceAllString(s, "<n>")
	return spaceRE.ReplaceAllString(strings.TrimSpace(s), " ")
}
