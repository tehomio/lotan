package security

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

// extraSecretRE recognises credential shapes redact.Secrets does not: Slack,
// Google, GitLab, npm, Stripe, Shopify and DigitalOcean-style tokens and compact JWTs, plus the
// GitHub, Vault and AWS prefixes again WITHOUT a leading word boundary so a
// token glued to preceding text ("31mghp_...") cannot slip past redact's
// \b-anchored prefix pattern. ScrubText applies it after redact.Secrets, and
// AssertNoRawSecret treats a match as a raw secret.
var extraSecretRE = regexp.MustCompile(
	`(?:(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]{8,}|hvs\.[A-Za-z0-9_-]{8,}|AKIA[0-9A-Z]{16}|xox[abposr]-[A-Za-z0-9-]{8,}|AIza[0-9A-Za-z_-]{30,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{30,}|` +
		`(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{12,}|shp(?:at|ca|pa|ss)_[A-Fa-f0-9]{32}|do[por]_v1_[A-Fa-f0-9]{64}|eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)

// scrubOnce strips whole escape sequences (so "[31m" parameter bytes cannot
// split or glue onto a token), runs the terminal scrubber, then redact.Secrets plus the extra
// shapes, then the terminal scrubber again so a control sequence spliced into
// a token cannot hide it from the first pass or survive the redaction.
func scrubOnce(s string) string {
	s = term.ScrubTerminalText(term.StripEscapeSequences(s))
	s = redact.Secrets(s)
	s = extraSecretRE.ReplaceAllString(s, redact.Placeholder)
	return term.ScrubTerminalText(term.StripEscapeSequences(s))
}

// ScrubText returns s with terminal control sequences and every recognised
// credential removed, truncated to at most limit bytes on a rune boundary
// (limit <= 0 means unbounded). Newlines are preserved; use ScrubLine for
// single-line fields. The result always satisfies AssertNoRawSecret and the
// limit: truncation never leaves half of a redaction placeholder behind, and
// a string that cannot be made clean within the limit collapses to "".
func ScrubText(s string, limit int) string {
	for range 4 {
		s = scrubFixedPoint(s)
		if limit > 0 && len(s) > limit {
			s = trimPartialPlaceholder(truncate(s, limit))
		}
		if (limit <= 0 || len(s) <= limit) && cleanText(s) {
			return s
		}
	}
	return ""
}

// ScrubLine is ScrubText for single-line fields: CR and LF collapse to
// spaces so the result never contains a line break. Escape sequences go FIRST:
// a terminal executes a CR or LF inside a sequence without ending it, so
// collapsing before stripping would turn "ESC CR [31m" into "ESC SP [31m" and
// hide the sequence from the strip.
func ScrubLine(s string, limit int) string {
	return ScrubText(collapseLines(term.StripEscapeSequences(s)), limit)
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func collapseLines(s string) string { return lineBreaks.Replace(s) }

func scrubFixedPoint(s string) string {
	for range 4 {
		next := scrubOnce(s)
		if next == s {
			break
		}
		s = next
	}
	return s
}

// cleanText reports whether s is stable under scrubbing and carries no
// credential signature.
func cleanText(s string) bool {
	return AssertNoRawSecret(s) == nil && term.ScrubTerminalText(s) == s
}

// trimPartialPlaceholder drops a trailing proper prefix of the redaction
// placeholder, which truncation may have cut in half ("token=[REDAC").
func trimPartialPlaceholder(s string) string {
	for n := len(redact.Placeholder) - 1; n > 0; n-- {
		if strings.HasSuffix(s, redact.Placeholder[:n]) {
			return s[:len(s)-n]
		}
	}
	return s
}

func truncate(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	s = s[:limit]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}

// ScrubFinding returns f with every free-text field scrubbed and bounded:
// the title to MaxTitleBytes, other strings to MaxFieldBytes. A finding from a
// secret scanner or with a credential-naming rule becomes a secret leak
// whatever its kind, and its title then names the rule instead of repeating
// the producer's text; a secret scanner's leak is critical. Any other
// non-cve title is kept only from a known non-secret tool with an identified
// rule, and only when it names no credential and holds nothing token-like.
// The secret type is normalised onto the closed vocabulary
// (NormalizeSecretType) for every kind.
//
// A secret leak keeps only its coordinates: repo, kind, source, severity,
// status, file path, line, commit, rule id, secret type, a leak identity token
// in external_id (see leakExternalID) and the synthesized title. Advisory,
// alias, package, ecosystem and version fields are cleared, detail is dropped,
// and a rule id that looks token-like is cleared. A leak is never refused:
// containment must still file its bead. Detail keeps only structural keys for
// any tool not known to be a non-secret tool (see ScrubDetail).
//
// Titles are built last, from the scrubbed output, so a raw rule id or secret
// type never reaches one. ScrubFinding is idempotent. The input is not
// modified.
func ScrubFinding(f Finding) Finding {
	s := func(v string, limit int) string { return ScrubLine(v, limit) }
	out := f
	if f.Kind != KindSecretLeak && isSecretResult(f) {
		// A secret scanner's result, or a rule naming a credential, is a
		// leak whatever kind the producer filed it under.
		out.Kind = KindSecretLeak
	}
	out.Schema = SchemaFinding
	out.Title = s(f.Title, MaxTitleBytes)
	if IsSecretScanner(f.Source) || detailIsSecretScanner(f.Detail) {
		// A secret scanner reports only leaks, and a leak is critical however
		// the report rated it (gitleaks SARIF carries no level at all).
		out.Severity = SeverityCritical
	}
	out.Repo = s(f.Repo, MaxFieldBytes)
	out.Source = s(f.Source, 64)
	out.ExternalID = s(f.ExternalID, MaxFieldBytes)
	out.AdvisoryID = s(f.AdvisoryID, MaxFieldBytes)
	out.PackageName = s(f.PackageName, MaxFieldBytes)
	out.Ecosystem = s(f.Ecosystem, MaxFieldBytes)
	out.InstalledVersion = s(f.InstalledVersion, MaxFieldBytes)
	out.FixedVersion = s(f.FixedVersion, MaxFieldBytes)
	out.FilePath = s(f.FilePath, MaxFieldBytes)
	out.RuleID = s(f.RuleID, MaxFieldBytes)
	out.SecretType = NormalizeSecretType(s(f.SecretType, MaxFieldBytes))
	out.Aliases = nil
	for i, a := range f.Aliases {
		if i == MaxAliases {
			break
		}
		out.Aliases = append(out.Aliases, s(a, MaxFieldBytes))
	}
	if out.Kind == KindSecretLeak {
		// Only coordinates persist for a leak; every other structural field
		// may carry the value a producer misfiled.
		out.AdvisoryID, out.Aliases, out.PackageName, out.Ecosystem = "", nil, "", ""
		out.InstalledVersion, out.FixedVersion = "", ""
		if hasTokenRun(out.RuleID) || hasSymbolTokenRun(out.RuleID) || structuralSecret(out.RuleID) {
			out.RuleID = "" // fail closed: a rule id filled with the match
		}
		out.ExternalID = leakExternalID(out.ExternalID)
	}
	// Second line of defence: whatever the kind or tool, a result whose rule
	// names a credential keeps neither free-text detail nor the producer's
	// title, which may quote the match. A cve is an advisory, not a result.
	credWord := out.Kind != KindCVE && mentionsCredential(append([]string{f.RuleID, f.SecretType, out.SecretType}, detailRuleIDs(f.Detail)...)...)
	out.Detail = scrubDetail(out.Kind, f.Source, f.RuleID, f.Detail, credWord)
	// Titles last, from the output: the decisions below classify the input,
	// but the text they place in a title comes from scrubbed output fields.
	switch {
	case out.Kind == KindSecretLeak:
		// The producer's title may quote the match, whether or not it already
		// filed a secret leak; name only the rule or secret type.
		out.Title = s(strings.TrimSuffix(strings.TrimSpace("Secret detected: "+ruleName(out)), ":"), MaxTitleBytes)
	case out.Kind == KindCVE:
		// An advisory summary, not text near a match.
	case strings.TrimSpace(out.Title) == "":
		// Left empty so Validate rejects a finding filed without a title.
	case credWord || !trustedTitle(f) || looksSecretBearing(out.Title) || looksSecretBearing(ScrubLine(f.Title, 0)):
		// The untruncated title is checked too: a token cut at the limit
		// leaves a prefix too short to look like one.
		// Only a known tool's title for an identified, credential-free rule
		// is kept, and only when it carries nothing token-like (as for a
		// SARIF message): anything else names the rule instead.
		out.Title = s(ruleTitle(out), MaxTitleBytes)
	}
	return out
}

// Leak identity tokens. A provider alert id ("secret-scanning:12") or lotan's
// own token is kept verbatim; any other external id may be the leaked value.
var (
	providerAlertIDRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}:[0-9]{1,20}$`)
	leakTokenRE       = regexp.MustCompile(`^leak-[0-9a-f]{16}$`)
)

// leakExternalID returns the external id a secret leak may keep: a provider
// alert id or a "leak-<16 hex>" token verbatim, any other non-empty value
// replaced by "leak-" and the first 16 hex characters of its SHA-256 (under a
// fixed domain prefix). The token keeps one identity per producer id, so
// location-less leaks stay distinct (see Fingerprint), without persisting the
// value; it is stable when re-scrubbed.
func leakExternalID(v string) string {
	if v == "" || providerAlertIDRE.MatchString(v) || leakTokenRE.MatchString(v) {
		return v
	}
	sum := sha256.Sum256([]byte("lotan-leak-external-id\x00" + v))
	return "leak-" + hex.EncodeToString(sum[:8])
}

// AssertNoRawSecret returns ErrRawSecret when text still carries a credential
// signature: anything redact.Secrets or the extra shapes would rewrite. The
// error never quotes the text. Stores call it on every persisted string and
// JSON document as the fail-closed backstop behind ScrubFinding.
func AssertNoRawSecret(text string) error {
	for _, t := range [...]string{text, term.ScrubTerminalText(text), term.ScrubTerminalText(term.StripEscapeSequences(text))} {
		if redact.Secrets(t) != t || extraSecretRE.MatchString(t) {
			return ErrRawSecret
		}
	}
	return nil
}

// AssertFindingClean runs AssertNoRawSecret over every text field of f and
// names the first offending field (never its value). It also refuses a
// secret_type outside the vocabulary (see IsSecretTypeVocabulary) and, for
// every kind but secret_leak, a structural field (external_id, advisory_id,
// aliases, package_name, ecosystem, installed_version, fixed_version,
// rule_id) that still looks like a credential (see structuralSecret). No
// credential word is checked in a structural field: "jwt-go" or
// "js/insufficient-password-hash" are legitimate values.
func AssertFindingClean(f Finding) error {
	check := func(name, v string) error {
		if AssertNoRawSecret(v) != nil {
			return fmt.Errorf("%w in %s", ErrRawSecret, name)
		}
		return nil
	}
	fields := [][2]string{
		{"title", f.Title}, {"repo", f.Repo}, {"external_id", f.ExternalID},
		{"advisory_id", f.AdvisoryID}, {"package_name", f.PackageName},
		{"ecosystem", f.Ecosystem}, {"installed_version", f.InstalledVersion},
		{"fixed_version", f.FixedVersion}, {"file_path", f.FilePath},
		{"rule_id", f.RuleID}, {"secret_type", f.SecretType}, {"source", f.Source},
	}
	for _, a := range f.Aliases {
		fields = append(fields, [2]string{"aliases", a})
	}
	for k, v := range f.Detail {
		fields = append(fields, [2]string{"detail", k}, [2]string{"detail", v})
	}
	for _, p := range fields {
		if err := check(p[0], p[1]); err != nil {
			return err
		}
	}
	if !IsSecretTypeVocabulary(f.SecretType) {
		return fmt.Errorf("%w in secret_type", ErrRawSecret)
	}
	if f.Kind == KindSecretLeak {
		return nil
	}
	structural := [][2]string{
		{"external_id", f.ExternalID}, {"advisory_id", f.AdvisoryID},
		{"package_name", f.PackageName}, {"ecosystem", f.Ecosystem},
		{"installed_version", f.InstalledVersion}, {"fixed_version", f.FixedVersion},
		{"rule_id", f.RuleID},
	}
	for _, a := range f.Aliases {
		structural = append(structural, [2]string{"aliases", a})
	}
	for _, p := range structural {
		if structuralSecret(p[1]) {
			return fmt.Errorf("%w in %s", ErrRawSecret, p[0])
		}
	}
	return nil
}

// AssertRotationClean is AssertFindingClean for rotation records.
func AssertRotationClean(r Rotation) error {
	for _, p := range [][2]string{
		{"rotation_id", r.RotationID}, {"repo", r.Repo}, {"rule_name", r.RuleName},
		{"trigger_kind", r.TriggerKind}, {"finding_id", r.FindingID},
		{"approval_id", r.ApprovalID}, {"backend", r.Backend},
		{"target_ref", r.TargetRef}, {"status", r.Status}, {"actor", r.Actor},
		{"error_message", r.ErrorMessage}, {"started_at", r.StartedAt},
		{"completed_at", r.CompletedAt},
	} {
		if AssertNoRawSecret(p[1]) != nil {
			return fmt.Errorf("%w in %s", ErrRawSecret, p[0])
		}
	}
	return nil
}

// finalize is the single exit every parser and decoder funnels through: it
// scrubs, fingerprints, validates and asserts a finding clean. It sets the
// default status and normalises coordinates before fingerprinting.
func finalize(f Finding) (Finding, error) {
	if f.Status == "" {
		f.Status = StatusOpen
	}
	f.Repo = strings.TrimSpace(f.Repo)
	f = ScrubFinding(f)
	f.Fingerprint = Fingerprint(f)
	if err := f.Validate(); err != nil {
		return Finding{}, err
	}
	if err := AssertFindingClean(f); err != nil {
		return Finding{}, err
	}
	return f, nil
}
