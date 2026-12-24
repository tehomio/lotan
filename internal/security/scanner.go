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

// matchedTextKeys are detail keys that carry text near a match; they persist
// only for a tool known not to be a secret scanner.
var matchedTextKeys = map[string]bool{
	"snippet": true, "codesnippet": true, "match": true, "matched": true,
	"matchedtext": true, "secret": true, "code": true, "context": true,
	"excerpt": true, "evidence": true, "raw": true, "rawtext": true, "text": true,
	"line": true, "linetext": true, "value": true, "content": true,
	"sourcecode": true, "message": true, "redacted": true,
}

// ScrubDetail returns the detail a finding may keep. A secret leak, and any
// finding from a secret scanner, keeps none. A finding from a tool that is not
// known to be a non-secret tool loses every key that can hold matched text.
// The rest is scrubbed. The input is not modified.
func ScrubDetail(kind Kind, source string, detail map[string]string) map[string]string {
	if len(detail) == 0 || kind == KindSecretLeak || IsSecretScanner(source) || IsSecretScanner(detail["tool"]) {
		return nil
	}
	known := IsKnownNonSecretTool(detail["tool"])
	out := make(map[string]string, len(detail))
	for k, v := range detail {
		if len(out) == MaxDetailEntries {
			break
		}
		if !known && matchedTextKeys[squashName(k)] {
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

// isSecretResult reports whether a non-secret-kind finding is in fact a
// secret-scanner result: its source or tool is a secret scanner, or its rule
// names a credential.
func isSecretResult(f Finding) bool {
	if f.Kind != KindSAST {
		return false
	}
	return IsSecretScanner(f.Source) || IsSecretScanner(f.Detail["tool"]) ||
		IsSecretName(f.RuleID) || IsSecretName(f.SecretType)
}
