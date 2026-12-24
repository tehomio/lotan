package security

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Ingest source names accepted by Parse.
const (
	SourceGeneric     = "generic"
	SourceGovulncheck = "govulncheck"
	SourceTrivy       = "trivy"
	SourceGitleaks    = "gitleaks"
	SourceSARIF       = "sarif"
)

// Reserved poll-owned finding sources populated by the GitHub alert poller.
// Non-admin push ingest callers cannot target or impersonate these sources.
const (
	SourceDependabot     = "dependabot"
	SourceSecretScanning = "github-secret-scanning"
)

// IsReservedPollSource reports whether source is owned by the server's
// GitHub alert poller and therefore disallowed for non-admin push ingest.
func IsReservedPollSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case SourceDependabot, SourceSecretScanning:
		return true
	}
	return false
}

// ParseOptions carries facts the report itself does not: the repository the
// findings belong to and the commit the scan ran against (used when a report
// entry carries none).
//
// Source is the ingest source the report was posted under (the path segment
// of POST /api/v1/security/ingest/{source}, or `lotan security record
// --source`). A finding that names no source of its own takes it instead of
// the format name, and when it names a secret scanner (detect-secrets,
// gitleaks, ...) every finding in the report is classified as a secret leak,
// whatever tool or source the report itself names.
type ParseOptions struct {
	Repo      string
	CommitSHA string
	Source    string
}

// Parse decodes a scanner report from one of the native sources into
// scrubbed, fingerprinted, validated findings. Input over MaxIngestBytes is
// rejected before decoding. The result may exceed MaxFindingsPerBatch; split
// it with Batches. Errors never quote report text.
func Parse(source string, data []byte, opts ParseOptions) ([]Finding, error) {
	if len(data) > MaxIngestBytes {
		return nil, ErrTooLarge
	}
	var raw []Finding
	var err error
	switch source {
	case SourceGeneric:
		var b Batch
		b, err = decodeBatchRaw(data)
		if err != nil {
			return nil, err
		}
		raw = b.Findings
		for i := range raw {
			if raw[i].Repo == "" {
				raw[i].Repo = b.Repo
			}
			if raw[i].Source == "" {
				raw[i].Source = b.Source
			}
		}
	case SourceGovulncheck:
		raw, err = parseGovulncheck(data)
	case SourceTrivy:
		raw, err = parseTrivy(data)
	case SourceGitleaks:
		raw, err = parseGitleaks(data)
	case SourceSARIF:
		raw, err = parseSARIF(data)
	default:
		return nil, ErrUnknownSource
	}
	if err != nil {
		return nil, err
	}
	return finalizeAll(source, raw, opts)
}

func finalizeAll(source string, raw []Finding, opts ParseOptions) ([]Finding, error) {
	out := make([]Finding, 0, len(raw))
	seen := make(map[string]int, len(raw))
	for i, f := range raw {
		if f.Repo == "" {
			f.Repo = opts.Repo
		}
		if f.CommitSHA == "" && (f.Kind == KindSecretLeak || f.Kind == KindSAST) {
			f.CommitSHA = opts.CommitSHA
		}
		if f.Source == "" {
			f.Source = firstNonEmpty(strings.TrimSpace(opts.Source), source)
		}
		if IsSecretScanner(opts.Source) {
			// The report came from a secret scanner, whatever it calls itself.
			f.Kind = KindSecretLeak
			f.Severity = SeverityCritical
		}
		g, err := finalize(f)
		if err != nil {
			return nil, fmt.Errorf("finding %d: %w", i, err)
		}
		// Collapse duplicates by fingerprint, keeping the most severe.
		if j, dup := seen[g.Fingerprint]; dup {
			if g.Severity.Rank() > out[j].Severity.Rank() {
				out[j] = g
			}
			continue
		}
		seen[g.Fingerprint] = len(out)
		out = append(out, g)
	}
	return out, nil
}

func decodeLoose(data []byte, v any) error {
	if err := json.Unmarshal(data, v); err != nil {
		return invalid("malformed JSON report")
	}
	return nil
}

// --- govulncheck -----------------------------------------------------------

type vulnOSV struct {
	ID       string   `json:"id"`
	Aliases  []string `json:"aliases"`
	Summary  string   `json:"summary"`
	Details  string   `json:"details"`
	Affected []struct {
		Package struct {
			Name      string `json:"name"`
			Ecosystem string `json:"ecosystem"`
		} `json:"package"`
	} `json:"affected"`
	DatabaseSpecific struct {
		Severity string `json:"severity"`
	} `json:"database_specific"`
}

type vulnFrame struct {
	Module   string `json:"module"`
	Version  string `json:"version"`
	Package  string `json:"package"`
	Function string `json:"function"`
}

type vulnFinding struct {
	OSV          string      `json:"osv"`
	FixedVersion string      `json:"fixed_version"`
	Trace        []vulnFrame `json:"trace"`
}

type vulnMessage struct {
	OSV     *vulnOSV     `json:"osv"`
	Finding *vulnFinding `json:"finding"`
}

// parseGovulncheck reads the `govulncheck -json` message stream (NDJSON or
// concatenated pretty-printed objects), joins each finding with its osv
// record by id, and emits one finding per (osv, module). Go's vulnerability
// database carries no CVSS score, so severity comes from reachability: a
// called symbol is high, an imported package or required module medium (kept
// for visibility, below the default triage floor). An osv record's
// database_specific.severity, when present, can raise but never lower it.
func parseGovulncheck(data []byte) ([]Finding, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	osvs := map[string]*vulnOSV{}
	type key struct{ osv, module string }
	type hit struct {
		f     vulnFinding
		level int // 0 module, 1 package, 2 symbol
	}
	var order []key
	hits := map[key]*hit{}
	for {
		var m vulnMessage
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalid("malformed govulncheck stream")
		}
		if m.OSV != nil {
			osvs[m.OSV.ID] = m.OSV
		}
		if m.Finding == nil || m.Finding.OSV == "" || len(m.Finding.Trace) == 0 {
			continue
		}
		top := m.Finding.Trace[0]
		level := 0
		switch {
		case top.Function != "":
			level = 2
		case top.Package != "":
			level = 1
		}
		k := key{m.Finding.OSV, top.Module}
		if h, ok := hits[k]; ok {
			if level > h.level {
				h.level = level
			}
			if h.f.FixedVersion == "" {
				h.f.FixedVersion = m.Finding.FixedVersion
			}
			continue
		}
		hits[k] = &hit{f: *m.Finding, level: level}
		order = append(order, k)
	}
	var out []Finding
	for _, k := range order {
		h := hits[k]
		top := h.f.Trace[0]
		f := Finding{
			Kind:             KindCVE,
			Severity:         SeverityMedium,
			AdvisoryID:       k.osv,
			PackageName:      top.Module,
			Ecosystem:        "Go",
			InstalledVersion: top.Version,
			FixedVersion:     h.f.FixedVersion,
			Title:            k.osv,
			Detail:           map[string]string{"reachability": [...]string{"module", "package", "symbol"}[h.level]},
		}
		if h.level == 2 {
			f.Severity = SeverityHigh
		}
		if o := osvs[k.osv]; o != nil {
			f.Aliases = o.Aliases
			if t := firstNonEmpty(o.Summary, firstLine(o.Details)); t != "" {
				f.Title = k.osv + ": " + t
			}
			if s := Severity(strings.ToLower(o.DatabaseSpecific.Severity)); s.Valid() && s.Rank() > f.Severity.Rank() {
				f.Severity = s
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// --- Trivy -----------------------------------------------------------------

// The Trivy decode structs have no Match, Code or Layer field: a secret's
// matched text is never read into memory by this package.
type trivyReport struct {
	Results []struct {
		Target          string `json:"Target"`
		Type            string `json:"Type"`
		Vulnerabilities []struct {
			VulnerabilityID  string `json:"VulnerabilityID"`
			PkgName          string `json:"PkgName"`
			InstalledVersion string `json:"InstalledVersion"`
			FixedVersion     string `json:"FixedVersion"`
			Severity         string `json:"Severity"`
			Title            string `json:"Title"`
		} `json:"Vulnerabilities"`
		Secrets []struct {
			RuleID    string `json:"RuleID"`
			Category  string `json:"Category"`
			Severity  string `json:"Severity"`
			Title     string `json:"Title"`
			StartLine int    `json:"StartLine"`
		} `json:"Secrets"`
	} `json:"Results"`
}

func parseTrivy(data []byte) ([]Finding, error) {
	var rep trivyReport
	if err := decodeLoose(data, &rep); err != nil {
		return nil, err
	}
	var out []Finding
	for _, r := range rep.Results {
		for _, v := range r.Vulnerabilities {
			title := firstNonEmpty(v.Title, v.VulnerabilityID)
			if v.Title != "" && v.VulnerabilityID != "" {
				title = v.VulnerabilityID + ": " + v.Title
			}
			out = append(out, Finding{
				Kind:             KindCVE,
				Severity:         mapWordSeverity(v.Severity),
				Title:            title,
				AdvisoryID:       v.VulnerabilityID,
				PackageName:      v.PkgName,
				Ecosystem:        r.Type,
				InstalledVersion: v.InstalledVersion,
				FixedVersion:     v.FixedVersion,
				FilePath:         r.Target,
			})
		}
		for _, s := range r.Secrets {
			out = append(out, Finding{
				Kind:       KindSecretLeak,
				Severity:   mapWordSeverity(firstNonEmpty(s.Severity, "critical")),
				Title:      firstNonEmpty(s.Title, s.Category, s.RuleID),
				FilePath:   r.Target,
				LineNumber: s.StartLine,
				RuleID:     s.RuleID,
				SecretType: firstNonEmpty(s.Category, s.RuleID),
			})
		}
	}
	return out, nil
}

func mapWordSeverity(s string) Severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return SeverityCritical
	case "high":
		return SeverityHigh
	case "medium", "moderate":
		return SeverityMedium
	case "low":
		return SeverityLow
	}
	return SeverityInfo
}

// --- gitleaks --------------------------------------------------------------

// gitleaksEntry deliberately omits Secret, Match, Message, Author and Email:
// anything that can hold the leaked value or text around it never decodes.
type gitleaksEntry struct {
	Description string `json:"Description"`
	StartLine   int    `json:"StartLine"`
	File        string `json:"File"`
	Commit      string `json:"Commit"`
	RuleID      string `json:"RuleID"`
}

func parseGitleaks(data []byte) ([]Finding, error) {
	trimmed := bytes.TrimSpace(data)
	if string(trimmed) == "null" || len(trimmed) == 0 {
		return nil, nil // gitleaks writes null or nothing for a clean scan
	}
	var entries []gitleaksEntry
	if err := decodeLoose(trimmed, &entries); err != nil {
		return nil, err
	}
	out := make([]Finding, 0, len(entries))
	for _, e := range entries {
		commit := e.Commit
		if !commitRE.MatchString(commit) {
			commit = "" // gitleaks reports an empty commit for --no-git scans
		}
		out = append(out, Finding{
			Kind:       KindSecretLeak,
			Severity:   SeverityCritical,
			Title:      firstNonEmpty(e.Description, e.RuleID, "secret detected"),
			FilePath:   e.File,
			LineNumber: e.StartLine,
			CommitSHA:  commit,
			RuleID:     e.RuleID,
			SecretType: e.RuleID,
		})
	}
	return out, nil
}

// --- SARIF 2.1.0 -----------------------------------------------------------

type sarifLog struct {
	Version string `json:"version"`
	Runs    []struct {
		Tool struct {
			Driver     sarifComponent   `json:"driver"`
			Extensions []sarifComponent `json:"extensions"`
		} `json:"tool"`
		Results []sarifResult `json:"results"`
	} `json:"runs"`
}

// sarifComponent is a toolComponent: the run's driver or one of its extensions.
type sarifComponent struct {
	Name  string      `json:"name"`
	GUID  string      `json:"guid"`
	Rules []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	ShortDescription struct {
		Text string `json:"text"`
	} `json:"shortDescription"`
	FullDescription struct {
		Text string `json:"text"`
	} `json:"fullDescription"`
	// Relationships link a rule to taxa such as a CWE entry.
	Relationships []struct {
		Target struct {
			ID            string `json:"id"`
			ToolComponent struct {
				Name string `json:"name"`
			} `json:"toolComponent"`
		} `json:"target"`
	} `json:"relationships"`
	DefaultConfiguration struct {
		Level string `json:"level"`
	} `json:"defaultConfiguration"`
	Properties sarifProps `json:"properties"`
}

type sarifProps struct {
	SecuritySeverity any      `json:"security-severity"`
	Tags             []string `json:"tags"`
}

type sarifResult struct {
	RuleID string `json:"ruleId"`
	// Rule and RuleIndex name the rule without a ruleId (SARIF 2.1.0
	// 3.27.5-3.27.6): a reportingDescriptorReference and an index into the
	// driver's rules array.
	Rule struct {
		ID            string `json:"id"`
		Index         *int   `json:"index"`
		ToolComponent *struct {
			Name  string `json:"name"`
			GUID  string `json:"guid"`
			Index *int   `json:"index"`
		} `json:"toolComponent"`
	} `json:"rule"`
	RuleIndex *int   `json:"ruleIndex"`
	Level     string `json:"level"`
	Message   struct {
		Text string `json:"text"`
	} `json:"message"`
	Locations []struct {
		PhysicalLocation struct {
			ArtifactLocation struct {
				URI string `json:"uri"`
			} `json:"artifactLocation"`
			Region struct {
				StartLine int `json:"startLine"`
				Snippet   struct {
					Text string `json:"text"`
				} `json:"snippet"`
			} `json:"region"`
		} `json:"physicalLocation"`
	} `json:"locations"`
	Properties sarifProps `json:"properties"`
}

const maxSnippetBytes = 256

// parseSARIF reads a SARIF 2.1.0 log. A result is a secret leak when the run's
// tool driver is a secret scanner (gitleaks, trufflehog, detect-secrets, ...)
// or when its rule id, name or tags name a credential (for a driver known to
// be a static-analysis tool, only when the rule also states an exposure or
// CWE-798/259); it then keeps only coordinates: no snippet and no message
// text, because both can quote the match. A result whose rule mentions a
// credential but is not a leak (a missing CSRF token check) keeps neither
// either. For every other result the region snippet is kept only when the
// driver is positively known not to be a secret scanner, and the message is
// only used as the title under the same condition.
func parseSARIF(data []byte) ([]Finding, error) {
	var log sarifLog
	if err := decodeLoose(data, &log); err != nil {
		return nil, err
	}
	if log.Version != "2.1.0" {
		return nil, invalid("unsupported SARIF version")
	}
	var out []Finding
	for _, run := range log.Runs {
		tool := run.Tool.Driver.Name
		// The driver and every extension may contribute results. If any of
		// them is a secret scanner the run is treated as one; a tool is only
		// known to be non-secret when all of them are.
		scanner := IsSecretScanner(tool)
		known := IsKnownNonSecretTool(tool)
		for _, ext := range run.Tool.Extensions {
			scanner = scanner || IsSecretScanner(ext.Name)
			known = known && IsKnownNonSecretTool(ext.Name)
		}
		for _, res := range run.Results {
			ruleID, rule, resolved := resolveSARIFRule(res, run.Tool.Driver, run.Tool.Extensions)
			// A rule that cannot be resolved may be the credential rule it
			// refers to: keep no message text and no snippet, even for a known
			// tool.
			trusted := known && resolved
			// A known static-analysis tool's rule naming a credential is a
			// leak only when it also states an exposure. Whatever the
			// classification, a result whose rule mentions a credential
			// keeps neither snippet nor message text: both can quote the
			// match.
			named := isSecretRule(ruleID, rule, res.Properties)
			secret := scanner || (named && (!known || isExposedRule(ruleID, rule, res.Properties)))
			credWord := named || mentionsCredential(append([]string{ruleID, rule.Name, rule.ShortDescription.Text, rule.FullDescription.Text},
				append(append([]string(nil), rule.Properties.Tags...), res.Properties.Tags...)...)...)
			trusted = trusted && !credWord
			sev := sarifSeverity(res, rule)
			if scanner {
				// A secret scanner reports only leaks; gitleaks sets no level.
				sev = SeverityCritical
			}
			f := Finding{
				Kind:     KindSAST,
				Severity: sev,
				RuleID:   ruleID,
				Detail:   map[string]string{"tool": tool},
			}
			if len(res.Locations) > 0 {
				loc := res.Locations[0].PhysicalLocation
				f.FilePath = strings.TrimPrefix(loc.ArtifactLocation.URI, "file://")
				f.LineNumber = loc.Region.StartLine
				// Checked whole: truncation can cut a token below the
				// length that makes it look like one.
				if !secret && trusted && loc.Region.Snippet.Text != "" && !looksSecretBearing(ScrubText(loc.Region.Snippet.Text, 0)) {
					f.Detail["snippet"] = ScrubText(loc.Region.Snippet.Text, maxSnippetBytes)
				}
			}
			switch {
			case secret:
				// The message of a secret result may quote the match; the
				// title comes from the rule's own description instead.
				f.Kind = KindSecretLeak
				f.SecretType = firstNonEmpty(rule.Name, ruleID)
				f.Title = firstNonEmpty(rule.ShortDescription.Text, strings.TrimSpace("Secret detected: "+ruleID))
			case trusted:
				f.Title = firstNonEmpty(firstLine(res.Message.Text), rule.ShortDescription.Text, ruleID)
			default:
				// An unknown tool's message, or any message of a rule that
				// mentions a credential, may quote a matched value.
				f.Title = firstNonEmpty(rule.ShortDescription.Text, ruleID)
			}
			if strings.TrimSpace(f.Title) == "" {
				f.Title = "SARIF result"
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// resolveSARIFRule names a result's rule the way SARIF allows: by ruleId, by
// rule.id, or by an index (ruleIndex or rule.index) into the rules of the
// component the reference points at: the driver, or the extension named by
// rule.toolComponent (index, then guid or name). It returns the rule id, the
// rule definition, and whether the reference could be resolved: a result that
// names no rule at all, or one that points at a component or index that does
// not exist, is unresolved.
func resolveSARIFRule(res sarifResult, driver sarifComponent, exts []sarifComponent) (string, sarifRule, bool) {
	id := firstNonEmpty(res.RuleID, res.Rule.ID)
	comp, compOK := driver, true
	explicit := false
	if tc := res.Rule.ToolComponent; tc != nil {
		explicit = true
		comp, compOK = sarifComponent{}, false
		switch {
		case tc.Index != nil:
			if *tc.Index >= 0 && *tc.Index < len(exts) {
				comp, compOK = exts[*tc.Index], true
			}
		case tc.GUID != "" || tc.Name != "":
			for _, e := range exts {
				if (tc.GUID != "" && e.GUID == tc.GUID) || (tc.GUID == "" && e.Name == tc.Name) {
					comp, compOK = e, true
					break
				}
			}
			if !compOK && (tc.GUID != "" && driver.GUID == tc.GUID || tc.GUID == "" && driver.Name == tc.Name) {
				comp, compOK = driver, true
			}
		}
	}
	if !compOK {
		return id, sarifRule{}, false
	}
	for _, r := range comp.Rules {
		if id != "" && r.ID == id {
			return id, r, true
		}
	}
	for _, idx := range []*int{res.RuleIndex, res.Rule.Index} {
		if idx != nil {
			if *idx >= 0 && *idx < len(comp.Rules) {
				return firstNonEmpty(id, comp.Rules[*idx].ID), comp.Rules[*idx], true
			}
			return id, sarifRule{}, false
		}
	}
	// A bare ruleId may be defined by the driver or by any extension; the
	// first definition wins. One defined nowhere has no metadata to check, so
	// it is unresolved.
	if explicit || id == "" {
		return id, sarifRule{}, false
	}
	for _, e := range exts {
		for _, r := range e.Rules {
			if r.ID == id {
				return id, r, true
			}
		}
	}
	return id, sarifRule{}, false
}

var credentialCWERE = regexp.MustCompile(`(?i)^(?:cwe-?)?(?:798|259)$`)

const (
	exposedQualifier = `(?:hard[- ]?coded|embedded|leaked|exposed|plain[- ]?text)`
	credentialNoun   = `(?:credentials?|passwords?|secrets?|tokens?|keys?)`
	// nearWords allows at most two words between qualifier and noun.
	nearWords = `(?:\W+\w+){0,2}\W+`
)

// exposedCredentialRE matches a qualifier and a credential noun within two
// words of each other, in either order: "Potential hardcoded credentials",
// "Embedded AWS secret key", "Password stored in plaintext".
var exposedCredentialRE = regexp.MustCompile(`(?i)\b` + exposedQualifier + nearWords + credentialNoun + `\b|\b` +
	credentialNoun + nearWords + exposedQualifier + `\b`)

// describesExposedCredential reports whether free text (a rule description
// or a producer title) names an exposed credential: a qualifier (hard-coded,
// embedded, leaked, exposed, plaintext) next to a credential noun. Bare nouns
// do not count, so "CSRF token not validated" or "Password reset without rate
// limiting" are not secret leaks, and neither is a qualifier that describes
// something else in the sentence ("Exposed endpoint lacks CSRF token").
func describesExposedCredential(text string) bool {
	return exposedCredentialRE.MatchString(text)
}

// isSecretRule reports whether a SARIF result's rule id, name or tags name a
// credential (token, key, pat, secret, password, credential, jwt, CWE-798), or
// its description text names an exposed credential.
func isSecretRule(id string, rule sarifRule, resProps sarifProps) bool {
	if IsSecretName(id) || IsSecretName(rule.Name) ||
		describesExposedCredential(rule.ShortDescription.Text) ||
		describesExposedCredential(rule.FullDescription.Text) {
		return true
	}
	for _, rel := range rule.Relationships {
		if strings.EqualFold(strings.TrimSpace(rel.Target.ToolComponent.Name), "CWE") &&
			credentialCWERE.MatchString(strings.TrimSpace(rel.Target.ID)) {
			return true
		}
	}
	for _, t := range append(append([]string(nil), rule.Properties.Tags...), resProps.Tags...) {
		if IsSecretName(t) {
			return true
		}
	}
	return false
}

// isExposedRule reports whether a rule that names a credential also states an
// exposure (see exposedCredentialName): the id, name or a tag carries a
// qualifier, secrets-ruleset path or CWE-798/259, a CWE relationship says so,
// or, when neither id, name nor tags name a credential, the description
// describes an exposed credential (gosec G101 names none in its id).
func isExposedRule(id string, rule sarifRule, resProps sarifProps) bool {
	tags := append(append([]string(nil), rule.Properties.Tags...), resProps.Tags...)
	if exposedCredentialName(id) || exposedCredentialName(rule.Name) {
		return true
	}
	named := IsSecretName(id) || IsSecretName(rule.Name)
	for _, t := range tags {
		if exposedCredentialName(t) {
			return true
		}
		named = named || IsSecretName(t)
	}
	for _, rel := range rule.Relationships {
		if strings.EqualFold(strings.TrimSpace(rel.Target.ToolComponent.Name), "CWE") &&
			credentialCWERE.MatchString(strings.TrimSpace(rel.Target.ID)) {
			return true
		}
	}
	return !named && (describesExposedCredential(rule.ShortDescription.Text) || describesExposedCredential(rule.FullDescription.Text))
}

// sarifSeverity maps a result to a Severity: a numeric security-severity
// (CVSS) property wins (>=9 critical, >=7 high, >=4 medium, >0 low), then the
// result level (error high, warning medium, note low, none info), then the
// rule's default level, defaulting to medium.
func sarifSeverity(res sarifResult, rule sarifRule) Severity {
	for _, v := range []any{res.Properties.SecuritySeverity, rule.Properties.SecuritySeverity} {
		var score float64
		switch t := v.(type) {
		case float64:
			score = t
		case string:
			score, _ = strconv.ParseFloat(strings.TrimSpace(t), 64)
		}
		switch {
		case score >= 9:
			return SeverityCritical
		case score >= 7:
			return SeverityHigh
		case score >= 4:
			return SeverityMedium
		case score > 0:
			return SeverityLow
		}
	}
	switch strings.ToLower(firstNonEmpty(res.Level, rule.DefaultConfiguration.Level)) {
	case "error":
		return SeverityHigh
	case "warning":
		return SeverityMedium
	case "note":
		return SeverityLow
	case "none":
		return SeverityInfo
	}
	return SeverityMedium
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}
