package security

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// Secret-scanner classification. A result from a secret scanner, or one whose
// rule names a credential, is a secret_leak and keeps no free text near the
// match. For a tool known to be a static analyser (CodeQL, Semgrep, gosec, ...)
// a credential word alone is not enough: the rule must also state an exposure
// (hard-coded, embedded, leaked, exposed, plaintext), be a secrets-ruleset rule,
// or carry CWE-798/259. Whatever its kind, a result with a credential word in
// its rule keeps no snippet, quoted message or free-text detail. Everything
// else only keeps a matched snippet or its producer's title when the producing
// tool is positively known not to be a secret scanner, its rule is identified,
// and the text looks free of credentials (looksSecretBearing).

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

// exposureQualifierRE matches a rule id, name or tag segment stating that a
// credential is exposed, in any separator style (hardcoded_password,
// hard-coded-credentials).
var exposureQualifierRE = regexp.MustCompile(`(?i)hard[-_. ]?coded|embedded|leaked|exposed|plain[-_. ]?text`)

// cweCredentialRE matches CWE-798 (hard-coded credentials) and CWE-259
// (hard-coded password) wherever they appear in a tag or identifier.
var cweCredentialRE = regexp.MustCompile(`(?i)cwe[-_]?(?:798|259)(?:\D|$)`)

var ruleSegmentSplitRE = regexp.MustCompile(`[./:\\]+`)

var camelBoundaryRE = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// knownNonSecretTools are static-analysis tools (lowercased, separators
// removed) that are known not to be secret scanners. A tool name matches when
// its squashed form is the entry or starts with it ("Semgrep OSS",
// "SonarQube", "codeql/javascript-queries"); a name merely containing one
// ("mykicsfork") is unknown. Only their free text may be kept.
var knownNonSecretTools = []string{
	"codeql", "semgrep", "gosec", "bandit", "eslint", "sonar", "snykcode",
	"brakeman", "staticcheck", "golangci", "checkov", "tfsec", "hadolint",
	"shellcheck", "pylint", "flawfinder", "cppcheck", "spotbugs", "findsecbugs",
	"psalm", "phpstan", "njsscan", "clangtidy", "clangstaticanalyzer", "kics",
	"govet", "revive", "rubocop", "devskim", "mobsf", "graudit", "findsecuritybugs",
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
		if strings.HasPrefix(n, t) {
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

// exposedCredentialName reports whether a rule id, rule name or tag that is
// already known to name a credential also states an exposure: CWE-798/259, an
// exposure qualifier in the same string, a "secrets" or "secret" path segment
// (Semgrep's secrets ruleset, a CodeQL "secret" tag), or a "detected-...-key"
// style segment. For a known static-analysis tool only these make a credential
// word a secret leak: "missing-token-validation" or "insufficient-password-hash"
// name a credential without exposing one.
func exposedCredentialName(s string) bool {
	if cweCredentialRE.MatchString(s) {
		return true
	}
	if !IsSecretName(s) {
		return false
	}
	if exposureQualifierRE.MatchString(s) {
		return true
	}
	for _, seg := range ruleSegmentSplitRE.Split(strings.ToLower(s), -1) {
		if seg == "secret" || seg == "secrets" || (strings.HasPrefix(seg, "detected") && IsSecretName(seg)) {
			return true
		}
	}
	return false
}

// tokenLikeRE matches a run of characters a credential is made of; see
// hasTokenRun. dottedTokenRE also spans dots, for a token split into short
// dot-separated parts.
var (
	tokenLikeRE   = regexp.MustCompile(`[A-Za-z0-9+/_=-]{16,}`)
	dottedTokenRE = regexp.MustCompile(`[A-Za-z0-9+/_=.-]{24,}`)
	digitRunRE    = regexp.MustCompile(`[0-9]{16,}`)
)

func hasDigitAndLetter(s string) bool {
	return strings.ContainsAny(s, "0123456789") && strings.IndexFunc(s, func(r rune) bool {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
	}) >= 0
}

// hasTokenRun reports whether s holds a run of 16 or more token characters
// mixing letters and digits (an API key, a hex or base64 secret), or a run of
// 24 or more that also spans dots and mixes upper case, lower case and digits
// ("AbCd.n6Ti3Ls8.Er1GwZq7.x9"). It fails closed: a long versioned identifier
// or a UUID also counts.
func hasTokenRun(s string) bool {
	for _, run := range tokenLikeRE.FindAllString(s, -1) {
		if hasDigitAndLetter(run) {
			return true
		}
	}
	for _, run := range dottedTokenRE.FindAllString(s, -1) {
		if hasDigitAndLetter(run) && strings.ToLower(run) != run && strings.ToUpper(run) != run {
			return true
		}
	}
	return digitRunRE.MatchString(s) // a PIN or card-like number
}

// hasSymbolTokenRun reports whether free text holds a word (delimited by
// whitespace or quotes) of 16 or more characters mixing letters and digits,
// symbols allowed: a password such as "Xk9!mQ2$vL7#pR4@zW" that punctuation
// splits into runs too short for hasTokenRun. It drops much ordinary code and
// many paths, so it is applied to free text only, never to structural values.
func hasSymbolTokenRun(s string) bool {
	for _, w := range strings.FieldsFunc(s, func(r rune) bool {
		return r <= ' ' || r == '"' || r == '\'' || r == '`'
	}) {
		if len(w) >= 16 && hasDigitAndLetter(w) {
			return true
		}
	}
	return false
}

// looksSecretBearing reports whether free text a producer wrote (a title, a
// snippet, a message) may carry a credential no redaction pattern recognises:
// it names a credential word, or it holds a token-like run (hasTokenRun,
// hasSymbolTokenRun). Run it on text that has already been scrubbed, so a
// recognised token is reduced to the redaction placeholder first.
func looksSecretBearing(s string) bool {
	return IsSecretName(s) || hasTokenRun(s) || hasSymbolTokenRun(s)
}

// mentionsCredential reports whether any of the rule metadata strings names a
// credential word. Used for the second line of defence, which applies to every
// result whatever its tool or classification.
func mentionsCredential(ss ...string) bool {
	for _, s := range ss {
		if IsSecretName(s) {
			return true
		}
	}
	return false
}

// toolIdentityKeys are the detail keys (lowercased, separators removed) that
// name the tool that produced a finding. They are the single source of truth
// for both classification (detailTools) and display (structuralDetailKeys), so
// a key that is shown as the tool can never be missed when classifying.
// source, detected_by and product count too: producers such as GitGuardian
// and SIEM exports name the scanner there, and treating them as identity only
// ever makes a finding stricter (a secret scanner named there makes it a
// leak; any other value must itself be a known non-secret tool).
var toolIdentityKeys = []string{
	"tool", "toolname", "scanner", "scannername", "driver", "drivername",
	"engine", "enginename", "analyzer", "analyzername", "producer",
	"producername", "generator", "generatorname", "scantool",
	"source", "sourcename", "detectedby", "product", "productname",
}

// toolIdentityHints mark any detail key (squashed) that may identify a tool;
// classification treats a secret scanner named under such a key as decisive,
// even when the key is not one of toolIdentityKeys. "source" is deliberately
// not a hint: source_file or source_path values are paths, not tools.
var toolIdentityHints = []string{"tool", "scanner", "driver", "engine", "analyzer", "producer", "generator", "detectedby", "product"}

// structuralDetailKeys are the detail keys (lowercased, separators removed)
// a tool not known to be a non-secret tool may keep: identifiers, versions and
// coordinates that never carry text near a match. Every other key, whatever
// its name, is dropped; a denylist of text-bearing names cannot be complete.
// The tool identity keys are structural, but their values are only kept when
// they name a known non-secret tool (see scrubDetail).
var structuralDetailKeys = func() map[string]bool {
	m := map[string]bool{
		"toolversion": true, "reachability": true,
		"ruleid": true, "rulename": true, "cwe": true, "cve": true, "cvss": true,
		"cvssscore": true, "cvssvector": true, "category": true, "confidence": true,
		"package": true, "packagename": true, "ecosystem": true, "version": true,
		"installedversion": true, "fixedversion": true, "path": true,
		"filepath": true, "file": true, "linenumber": true, "startline": true,
		"endline": true, "column": true, "startcolumn": true, "endcolumn": true,
	}
	for _, k := range toolIdentityKeys {
		m[squashName(k)] = true
	}
	return m
}()

func isToolIdentityKey(squashed string) bool {
	for _, k := range toolIdentityKeys {
		if squashName(k) == squashed {
			return true
		}
	}
	return false
}

// detailTools returns every tool name in the detail: the values under all
// tool identity keys (identity) and the values under any key that merely looks
// like one (hinted, a superset of identity), matched with case and separators
// ignored.
func detailTools(detail map[string]string) (identity, hinted []string) {
	for k, v := range detail {
		n := squashName(k)
		if strings.HasSuffix(n, "version") {
			continue // toolversion, productversion: a version, not a tool
		}
		if isToolIdentityKey(n) {
			identity = append(identity, v)
			hinted = append(hinted, v)
			continue
		}
		for _, h := range toolIdentityHints {
			if strings.Contains(n, h) {
				hinted = append(hinted, v)
				break
			}
		}
	}
	return identity, hinted
}

// secretScannerNames are secret scanners (squashed) matched by whole name or
// prefix; see namesSecretScanner.
var secretScannerNames = []string{
	"gitleaks", "trufflehog", "ggshield", "gitguardian", "detectsecrets",
	"githubsecretscanning", "secretscanning", "whispers", "noseyparker",
	"talisman", "gitrob", "shhgit", "credscan",
}

// namesSecretScanner reports whether a value names a secret scanner by its
// whole squashed name or a prefix of it ("GitGuardian", "gitleaks v8").
func namesSecretScanner(v string) bool {
	n := squashName(v)
	for _, t := range secretScannerNames {
		if strings.HasPrefix(n, t) {
			return true
		}
	}
	return false
}

// looseIdentityKey reports whether a (squashed) detail key may hold
// something other than a tool name: source, product and detected_by often
// carry a path or code (ESLint's per-message source), so a secret scanner is
// only recognised there by name, never by a word such as "secret" or
// "credential" inside the value.
func looseIdentityKey(n string) bool {
	switch n {
	case "source", "sourcename", "product", "productname", "detectedby":
		return true
	}
	return strings.Contains(n, "product") || strings.Contains(n, "detectedby")
}

// detailIsSecretScanner reports whether any tool-identifying detail value
// names a secret scanner.
func detailIsSecretScanner(detail map[string]string) bool {
	for k, v := range detail {
		n := squashName(k)
		if strings.HasSuffix(n, "version") {
			continue
		}
		if looseIdentityKey(n) {
			if namesSecretScanner(v) {
				return true
			}
			continue
		}
		hinted := isToolIdentityKey(n)
		for _, h := range toolIdentityHints {
			hinted = hinted || strings.Contains(n, h)
		}
		if hinted && IsSecretScanner(v) {
			return true
		}
	}
	return false
}

// detailKnownNonSecret reports whether the detail names at least one tool and
// every tool it names is known not to be a secret scanner.
func detailKnownNonSecret(detail map[string]string) bool {
	identity, hinted := detailTools(detail)
	named := false
	for _, v := range hinted {
		if strings.TrimSpace(v) != "" {
			named = true
		}
	}
	if !named {
		return false
	}
	for _, v := range hinted {
		if strings.TrimSpace(v) != "" && !IsKnownNonSecretTool(v) {
			return false
		}
	}
	return len(identity) > 0
}

// ruleDetailKeys are the detail keys (squashed) that identify the rule a tool
// matched, for tools whose findings carry no rule id of their own (a generic
// batch such as semgrep's check_id).
var ruleDetailKeys = map[string]bool{
	"checkid": true, "checkname": true, "rule": true, "ruleid": true,
	"rulename": true, "testid": true,
}

// detailRuleIDs returns the non-empty values under rule-identifying detail
// keys, sorted so a title derived from them is stable.
func detailRuleIDs(detail map[string]string) []string {
	var ids []string
	for k, v := range detail {
		if ruleDetailKeys[squashName(k)] && strings.TrimSpace(v) != "" {
			ids = append(ids, v)
		}
	}
	sort.Strings(ids)
	return ids
}

// ScrubDetail returns the detail a finding may keep. A secret leak, and any
// finding from a secret scanner, keeps none. A finding from a tool that is not
// known to be a non-secret tool, whose rule is unresolved (no rule id and no
// rule-identifying detail key), or whose rule id names a credential (second
// line of defence, any kind but cve), keeps only structuralDetailKeys. A
// known tool's free-text values are kept only when they do not look
// secret-bearing (see looksSecretBearing). Every value is scrubbed. The input
// is not modified.
func ScrubDetail(kind Kind, source, ruleID string, detail map[string]string) map[string]string {
	return scrubDetail(kind, source, ruleID, detail, false)
}

func scrubDetail(kind Kind, source, ruleID string, detail map[string]string, credWord bool) map[string]string {
	if len(detail) == 0 || kind == KindSecretLeak || IsSecretScanner(source) || detailIsSecretScanner(detail) {
		return nil
	}
	// A rule that cannot be identified may be the credential rule its text
	// matched: trust no free-text key, even for a known tool.
	ruleIDs := detailRuleIDs(detail)
	resolved := strings.TrimSpace(ruleID) != "" || len(ruleIDs) > 0
	credWord = credWord || mentionsCredential(append([]string{ruleID}, ruleIDs...)...)
	known := resolved && (!credWord || kind == KindCVE) && detailKnownNonSecret(detail)
	out := make(map[string]string, len(detail))
	for k, v := range detail {
		if len(out) == MaxDetailEntries {
			break
		}
		n := squashName(k)
		structural := structuralDetailKeys[n]
		if !known && !structural {
			continue
		}
		// Every check runs on the untruncated text as well as the kept
		// text: a token cut at the limit leaves a prefix too short to look
		// like one.
		key := ScrubLine(k, 64)
		if !structural && (looksSecretBearing(key) || looksSecretBearing(ScrubLine(k, 0))) {
			continue // a producer may put the match in a key name
		}
		full := ScrubText(v, 0)
		v = ScrubText(v, MaxFieldBytes)
		switch {
		case isToolIdentityKey(n):
			// A tool identity value classifies whatever it holds, but is
			// only kept when it names a known non-secret tool: under keys
			// such as source or product a producer may put code (ESLint's
			// per-message source) or the match itself.
			if !IsKnownNonSecretTool(v) || looksSecretBearing(v) || looksSecretBearing(full) {
				continue
			}
		case !structural && (looksSecretBearing(v) || looksSecretBearing(full)):
			continue
		case structural && (hasTokenRun(v) || hasTokenRun(full)):
			// A structural value (category, confidence, version, ...) is an
			// identifier, not prose; one holding a token-like run is dropped.
			continue
		}
		out[key] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ScrubDetailJSON is ScrubDetail for a stored detail_json document. It
// returns nil when nothing may be shown or the document is not a string map.
func ScrubDetailJSON(kind, source, ruleID, detailJSON string) map[string]string {
	if detailJSON == "" || detailJSON == "{}" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(detailJSON), &m) != nil {
		return nil
	}
	return ScrubDetail(Kind(kind), source, ruleID, m)
}

// isSecretResult reports whether a finding is in fact a secret-scanner
// result, whatever kind its producer filed it under: its source or tool is a
// secret scanner, or its rule id or secret type names a credential. Package
// and advisory names are never consulted, so a CVE on a package such as
// "jwt-go" stays a cve.
func isSecretResult(f Finding) bool {
	if IsSecretScanner(f.Source) || detailIsSecretScanner(f.Detail) {
		return true
	}
	if f.Kind == KindCVE {
		// An advisory is not a secret finding unless a secret scanner produced
		// it: an id such as SNYK-JS-JSONWEBTOKEN-... names a package, so rule
		// ids are never matched against credential names for a cve.
		return false
	}
	known := knownToolFinding(f)
	names := append([]string{f.RuleID, f.SecretType, NormalizeSecretType(f.SecretType)}, detailRuleIDs(f.Detail)...)
	for _, n := range names {
		if IsSecretName(n) && (!known || exposedCredentialName(n)) {
			return true
		}
	}
	for k, v := range f.Detail {
		if squashName(k) == "cwe" && (cweCredentialRE.MatchString(v) || credentialCWERE.MatchString(strings.TrimSpace(v))) {
			return true
		}
	}
	// A producer title stating an exposed credential ("Hardcoded password
	// ...") is a leak report whatever the tool or rule.
	return describesExposedCredential(f.Title)
}

// trustedTitle reports whether a finding's producer title may be kept at
// all: its rule is identified and its tool is known not to be a secret
// scanner, as for a SARIF message. An unknown tool's or unresolved rule's
// title may quote the match.
func trustedTitle(f Finding) bool {
	resolved := strings.TrimSpace(f.RuleID) != "" || len(detailRuleIDs(f.Detail)) > 0
	return resolved && knownToolFinding(f)
}

// ruleTitle names a finding from its rule metadata only.
func ruleTitle(f Finding) string {
	return firstNonEmpty(ruleName(f), "Security finding")
}

// ruleName is the first of the rule id, secret type and detail rule ids, or
// "" when there is none or it holds a token-like run (a rule id a producer
// filled with the match).
func ruleName(f Finding) string {
	name := firstNonEmpty(f.RuleID, f.SecretType, firstNonEmpty(detailRuleIDs(f.Detail)...))
	if hasTokenRun(ScrubLine(name, MaxFieldBytes)) {
		return ""
	}
	return name
}

// knownToolFinding reports whether the tool behind f is known not to be a
// secret scanner: every tool its detail names, or, with none named, its
// source.
func knownToolFinding(f Finding) bool {
	_, hinted := detailTools(f.Detail)
	for _, v := range hinted {
		if strings.TrimSpace(v) != "" {
			return detailKnownNonSecret(f.Detail)
		}
	}
	return IsKnownNonSecretTool(f.Source)
}
