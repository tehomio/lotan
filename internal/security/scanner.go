package security

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Secret-scanner classification. A result from a secret scanner, or one whose
// rule names a credential, is a secret_leak and keeps no free text near the
// match. Everything else only keeps a matched snippet when the producing tool
// is positively known not to be a secret scanner.

// secretScannerRE matches a tool or source name (lowercased, with spaces,
// dashes, dots and underscores removed) that belongs to a secret scanner.
var secretScannerRE = regexp.MustCompile(`secret|credential|gitleaks|trufflehog|ggshield|gitguardian|whispers|noseyparker|talisman|gitrob|shhgit|credscan|passwordscan|keyscan`)

// secretNameRE matches substrings of a rule id, name or tag that name a
// credential. Short words that occur inside unrelated words ("key" in
// "keyboard", "pat" in "path") are matched as whole segments instead; see
// secretSegments.
var secretNameRE = regexp.MustCompile(`(?i)secret|credential|passw(?:or)?d|token|jwt|api[-_. ]?key|private[-_. ]?key|access[-_. ]?key|hardcoded[-_. ]?key|cwe-?(?:798|259)`)

var secretSegments = map[string]bool{
	"key": true, "keys": true, "pat": true, "pats": true, "pwd": true,
	"cred": true, "creds": true, "apikey": true,
}

var camelBoundaryRE = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// knownNonSecretTools are static-analysis tools (lowercased, separators
// removed, matched by substring) that are known not to be secret scanners.
// Only their snippets may be kept.
var knownNonSecretTools = []string{
	"codeql", "semgrep", "gosec", "bandit", "eslint", "sonar", "snykcode",
	"brakeman", "staticcheck", "golangci", "checkov", "tfsec", "hadolint",
	"shellcheck", "pylint", "flawfinder", "cppcheck", "spotbugs", "findsecbugs",
	"psalm", "phpstan", "njsscan", "clangtidy", "clangstaticanalyzer", "kics",
	"govet", "revive", "rubocop", "devskim", "mobsf", "graudit",
}

func squashName(s string) string {
	return strings.NewReplacer(" ", "", "-", "", "_", "", ".", "").Replace(strings.ToLower(s))
}

// IsSecretScanner reports whether name (a tool driver name or ingest source)
// belongs to a secret scanner such as gitleaks, trufflehog, detect-secrets or
// GitHub secret scanning.
func IsSecretScanner(name string) bool {
	n := squashName(name)
	return n != "" && secretScannerRE.MatchString(n)
}

// IsKnownNonSecretTool reports whether name is a tool known not to be a
// secret scanner. An unknown or empty tool is not known.
func IsKnownNonSecretTool(name string) bool {
	n := squashName(name)
	if n == "" || IsSecretScanner(name) {
		return false
	}
	for _, t := range knownNonSecretTools {
		if strings.Contains(n, t) {
			return true
		}
	}
	return false
}

// IsSecretName reports whether a rule id, rule name or tag names a token, key,
// pat, secret, password, credential or jwt.
func IsSecretName(s string) bool {
	if s == "" {
		return false
	}
	if secretNameRE.MatchString(s) {
		return true
	}
	for _, seg := range strings.FieldsFunc(camelBoundaryRE.ReplaceAllString(s, "$1 $2"), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}) {
		if secretSegments[strings.ToLower(seg)] {
			return true
		}
	}
	return false
}

// structuralDetailKeys are the detail keys (lowercased, separators removed)
// a tool not known to be a non-secret tool may keep: identifiers, versions and
// coordinates that never carry text near a match. Every other key, whatever
// its name, is dropped; a denylist of text-bearing names cannot be complete.
var structuralDetailKeys = map[string]bool{
	"tool": true, "toolname": true, "toolversion": true, "reachability": true,
	"ruleid": true, "rulename": true, "cwe": true, "cve": true, "cvss": true,
	"cvssscore": true, "cvssvector": true, "category": true, "confidence": true,
	"package": true, "packagename": true, "ecosystem": true, "version": true,
	"installedversion": true, "fixedversion": true, "path": true,
	"filepath": true, "file": true, "linenumber": true, "startline": true,
	"endline": true, "column": true, "startcolumn": true, "endcolumn": true,
}

// detailTool returns the detail's tool name, matching the key the way the
// structural-key check does (case and separators ignored).
func detailTool(detail map[string]string) string {
	if v, ok := detail["tool"]; ok {
		return v
	}
	for k, v := range detail {
		if squashName(k) == "tool" {
			return v
		}
	}
	return ""
}

// ScrubDetail returns the detail a finding may keep. A secret leak, and any
// finding from a secret scanner, keeps none. A finding from a tool that is not
// known to be a non-secret tool keeps only structuralDetailKeys. The rest is
// scrubbed. The input is not modified.
func ScrubDetail(kind Kind, source string, detail map[string]string) map[string]string {
	if len(detail) == 0 || kind == KindSecretLeak || IsSecretScanner(source) || IsSecretScanner(detailTool(detail)) {
		return nil
	}
	known := IsKnownNonSecretTool(detailTool(detail))
	out := make(map[string]string, len(detail))
	for k, v := range detail {
		if len(out) == MaxDetailEntries {
			break
		}
		if !known && !structuralDetailKeys[squashName(k)] {
			continue
		}
		out[ScrubLine(k, 64)] = ScrubText(v, MaxFieldBytes)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ScrubDetailJSON is ScrubDetail for a stored detail_json document. It
// returns "" when nothing may be shown or the document is not a string map.
func ScrubDetailJSON(kind, source, detailJSON string) map[string]string {
	if detailJSON == "" || detailJSON == "{}" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(detailJSON), &m) != nil {
		return nil
	}
	return ScrubDetail(Kind(kind), source, m)
}

// isSecretResult reports whether a finding is in fact a secret-scanner
// result, whatever kind its producer filed it under: its source or tool is a
// secret scanner, or its rule id or secret type names a credential. Package
// and advisory names are never consulted, so a CVE on a package such as
// "jwt-go" stays a cve.
func isSecretResult(f Finding) bool {
	if IsSecretScanner(f.Source) || IsSecretScanner(detailTool(f.Detail)) {
		return true
	}
	if f.Kind == KindCVE && (f.AdvisoryID != "" || f.PackageName != "") {
		// Advisory metadata from a non-secret scanner: an advisory id such as
		// SNYK-JS-JSONWEBTOKEN-... names a package, not a credential.
		return false
	}
	return IsSecretName(f.RuleID) || IsSecretName(f.SecretType)
}
