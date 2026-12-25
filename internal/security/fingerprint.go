package security

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strconv"
	"strings"
)

// FingerprintLabelPrefix prefixes the bead label that carries a fingerprint.
const FingerprintLabelPrefix = "security-fp:"

// Fingerprint returns the deterministic 16-hex SHA-256 prefix identifying f
// across re-ingests. It hashes non-secret coordinates only, so the same leak
// or advisory keeps one identity whatever its secret value:
//
//	cve                 repo|kind|advisory|package
//	secret_leak, sast   repo|kind|rule|path|line|commit
//	appsec_audit        repo|kind|rule|path|line
//
// When a finding has neither advisory nor rule the provider's external_id
// stands in: repo|kind|external_id. A secret_leak with a rule (or secret
// type) but no file, line or commit appends its external_id to the rule
// parts, so location-less leaks of one type (GitHub secret-scanning alerts,
// "generic" leaks) keep one identity per alert. Fingerprint runs on scrubbed
// output, where a leak's external_id is already a provider alert id or a
// "leak-" token (see ScrubFinding), so the identity is recomputable on every
// re-scrub without hashing the cleared fields. Inputs are trimmed and
// normalised (kind, advisory and commit case-folded; paths cleaned to forward
// slashes).
func Fingerprint(f Finding) string {
	repo := strings.ToLower(strings.TrimSpace(f.Repo))
	kind := string(f.Kind)
	advisory := strings.ToUpper(strings.TrimSpace(f.AdvisoryID))
	rule := strings.TrimSpace(f.RuleID)
	if rule == "" {
		rule = strings.TrimSpace(f.SecretType)
	}
	pkg := strings.ToLower(strings.TrimSpace(f.PackageName))
	file := cleanPath(f.FilePath)
	line := ""
	if f.LineNumber > 0 {
		line = strconv.Itoa(f.LineNumber)
	}
	commit := strings.ToLower(strings.TrimSpace(f.CommitSHA))

	var parts []string
	switch {
	case f.Kind == KindCVE && advisory != "":
		parts = []string{repo, kind, advisory, pkg}
	case f.Kind == KindCVE && rule == "" && strings.TrimSpace(f.ExternalID) != "":
		parts = []string{repo, kind, strings.TrimSpace(f.ExternalID)}
	case rule != "":
		parts = []string{repo, kind, rule, file, line}
		if f.Kind == KindSecretLeak || f.Kind == KindSAST {
			parts = append(parts, commit)
		}
		if ext := strings.TrimSpace(f.ExternalID); f.Kind == KindSecretLeak && file == "" && line == "" && commit == "" && ext != "" {
			parts = append(parts, ext)
		}
	case strings.TrimSpace(f.ExternalID) != "":
		parts = []string{repo, kind, strings.TrimSpace(f.ExternalID)}
	default:
		parts = []string{repo, kind, advisory, pkg, file, line, commit}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func cleanPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	return strings.TrimPrefix(path.Clean(p), "./")
}

// FingerprintLabel returns the bead label "security-fp:<fp>".
func FingerprintLabel(fp string) string { return FingerprintLabelPrefix + fp }

// ParseFingerprintLabel extracts the fingerprint from a security-fp label.
func ParseFingerprintLabel(label string) (string, bool) {
	fp, ok := strings.CutPrefix(label, FingerprintLabelPrefix)
	if !ok || !fingerprintRE.MatchString(fp) {
		return "", false
	}
	return fp, true
}
