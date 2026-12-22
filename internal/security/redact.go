package security

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

// extraSecretRE recognises credential shapes redact.Secrets does not: Slack,
// Google, GitLab, npm and Stripe-style tokens and compact JWTs, plus the
// GitHub, Vault and AWS prefixes again WITHOUT a leading word boundary so a
// token glued to preceding text ("31mghp_...") cannot slip past redact's
// \b-anchored prefix pattern. ScrubText applies it after redact.Secrets, and
// AssertNoRawSecret treats a match as a raw secret.
var extraSecretRE = regexp.MustCompile(
	`(?:(?:gh[pousr]_|github_pat_)[A-Za-z0-9_]{8,}|hvs\.[A-Za-z0-9_-]{8,}|AKIA[0-9A-Z]{16}|xox[abposr]-[A-Za-z0-9-]{8,}|AIza[0-9A-Za-z_-]{30,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{30,}|` +
		`(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{12,}|eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)

// scrubOnce runs the terminal scrubber, then redact.Secrets plus the extra
// shapes, then the terminal scrubber again so a control sequence spliced into
// a token cannot hide it from the first pass or survive the redaction.
func scrubOnce(s string) string {
	s = term.ScrubTerminalText(s)
	s = redact.Secrets(s)
	s = extraSecretRE.ReplaceAllString(s, redact.Placeholder)
	return term.ScrubTerminalText(s)
}

// ScrubText returns s with terminal control sequences and every recognised
// credential removed, truncated to at most limit bytes on a rune boundary.
// It is synchronous and applies redaction until a fixed point.
func ScrubText(s string, limit int) string {
	for range 4 {
		next := scrubOnce(s)
		if next == s {
			break
		}
		s = next
	}
	return truncate(s, limit)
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
// the title to MaxTitleBytes, other strings to MaxFieldBytes. Detail is
// dropped entirely for secret leaks, where only coordinates (file, line,
// commit, rule, secret type) may persist. The input is not modified.
func ScrubFinding(f Finding) Finding {
	s := func(v string, limit int) string { return ScrubText(v, limit) }
	out := f
	out.Schema = SchemaFinding
	out.Title = s(f.Title, MaxTitleBytes)
	out.Repo = s(f.Repo, MaxFieldBytes)
	out.ExternalID = s(f.ExternalID, MaxFieldBytes)
	out.AdvisoryID = s(f.AdvisoryID, MaxFieldBytes)
	out.PackageName = s(f.PackageName, MaxFieldBytes)
	out.Ecosystem = s(f.Ecosystem, MaxFieldBytes)
	out.InstalledVersion = s(f.InstalledVersion, MaxFieldBytes)
	out.FixedVersion = s(f.FixedVersion, MaxFieldBytes)
	out.FilePath = s(f.FilePath, MaxFieldBytes)
	out.RuleID = s(f.RuleID, MaxFieldBytes)
	out.SecretType = s(f.SecretType, MaxFieldBytes)
	out.Aliases = nil
	for i, a := range f.Aliases {
		if i == MaxAliases {
			break
		}
		out.Aliases = append(out.Aliases, s(a, MaxFieldBytes))
	}
	out.Detail = nil
	if f.Kind != KindSecretLeak && len(f.Detail) > 0 {
		out.Detail = make(map[string]string, len(f.Detail))
		for k, v := range f.Detail {
			if len(out.Detail) == MaxDetailEntries {
				break
			}
			out.Detail[s(k, 64)] = s(v, MaxFieldBytes)
		}
	}
	return out
}

// AssertNoRawSecret returns ErrRawSecret when text still carries a credential
// signature: anything redact.Secrets or the extra shapes would rewrite. The
// error never quotes the text. Stores call it on every persisted string and
// JSON document as the fail-closed backstop behind ScrubFinding.
func AssertNoRawSecret(text string) error {
	if redact.Secrets(text) != text || extraSecretRE.MatchString(text) {
		return ErrRawSecret
	}
	return nil
}

// AssertFindingClean runs AssertNoRawSecret over every text field of f and
// names the first offending field (never its value).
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
		{"rule_id", f.RuleID}, {"secret_type", f.SecretType},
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
	return nil
}

// AssertRotationClean is AssertFindingClean for rotation records.
func AssertRotationClean(r Rotation) error {
	for name, v := range map[string]string{
		"rule_name": r.RuleName, "target_ref": r.TargetRef, "actor": r.Actor,
		"error_message": r.ErrorMessage, "repo": r.Repo,
	} {
		if AssertNoRawSecret(v) != nil {
			return fmt.Errorf("%w in %s", ErrRawSecret, name)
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
