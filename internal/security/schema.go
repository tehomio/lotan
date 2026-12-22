package security

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Schema identifiers carried in the "schema" field of every wire document.
const (
	SchemaFinding    = "lotan.security.finding/v1"
	SchemaRotation   = "lotan.security.rotation/v1"
	SchemaCLI        = "lotan.security.cli/v1"
	SchemaSupervisor = "lotan.supervisor.security/v1"
)

// Size bounds enforced at ingest.
const (
	// MaxIngestBytes caps one ingest request body or report file.
	MaxIngestBytes = 4 << 20
	// MaxFindingsPerBatch caps the findings in one batch.
	MaxFindingsPerBatch = 500
	// MaxTitleBytes caps a finding title.
	MaxTitleBytes = 512
	// MaxFieldBytes caps every other free-form finding string field.
	MaxFieldBytes = 1024
	// MaxAliases caps Finding.Aliases.
	MaxAliases = 16
	// MaxDetailEntries caps Finding.Detail.
	MaxDetailEntries = 16
)

// Sentinel errors. None of them, nor any error wrapping them, quotes input
// text, so a rejected document can never echo a secret.
var (
	ErrTooLarge        = errors.New("security: document exceeds size limit")
	ErrTooManyFindings = errors.New("security: too many findings in one batch")
	ErrInvalid         = errors.New("security: invalid document")
	ErrUnknownSource   = errors.New("security: unknown ingest source")
	ErrRawSecret       = errors.New("security: raw secret signature present")
)

// Kind classifies a finding.
type Kind string

// Finding kinds.
const (
	KindCVE         Kind = "cve"
	KindSecretLeak  Kind = "secret_leak"
	KindSAST        Kind = "sast"
	KindAppSecAudit Kind = "appsec_audit"
)

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool {
	switch k {
	case KindCVE, KindSecretLeak, KindSAST, KindAppSecAudit:
		return true
	}
	return false
}

// Severity grades a finding.
type Severity string

// Finding severities, most severe first.
const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
	SeverityInfo     Severity = "info"
)

// Rank orders severities (critical 4 .. info 0); unknown severities rank -1.
func (s Severity) Rank() int {
	switch s {
	case SeverityCritical:
		return 4
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 1
	case SeverityInfo:
		return 0
	}
	return -1
}

// Valid reports whether s is a known severity.
func (s Severity) Valid() bool { return s.Rank() >= 0 }

// AtLeast reports whether s is at or above floor. An invalid s or floor is
// never at least anything.
func (s Severity) AtLeast(floor Severity) bool {
	return s.Valid() && floor.Valid() && s.Rank() >= floor.Rank()
}

// Status is a finding's lifecycle state.
type Status string

// Finding statuses.
const (
	StatusOpen      Status = "open"
	StatusTriaged   Status = "triaged"
	StatusPRLinked  Status = "pr_linked"
	StatusFixed     Status = "fixed"
	StatusDismissed Status = "dismissed"
	StatusContained Status = "contained"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case StatusOpen, StatusTriaged, StatusPRLinked, StatusFixed, StatusDismissed, StatusContained:
		return true
	}
	return false
}

// Finding is one security finding as it crosses a trust boundary. It has no
// field that can carry a raw secret value; Detail is dropped for secret
// leaks. Field names mirror the hub_security_findings columns.
type Finding struct {
	Schema           string            `json:"schema,omitempty"`
	Repo             string            `json:"repo,omitempty"`
	Fingerprint      string            `json:"fingerprint,omitempty"`
	Kind             Kind              `json:"kind"`
	Source           string            `json:"source,omitempty"`
	ExternalID       string            `json:"external_id,omitempty"`
	Severity         Severity          `json:"severity"`
	Status           Status            `json:"status,omitempty"`
	Title            string            `json:"title"`
	AdvisoryID       string            `json:"advisory_id,omitempty"`
	Aliases          []string          `json:"aliases,omitempty"`
	PackageName      string            `json:"package_name,omitempty"`
	Ecosystem        string            `json:"ecosystem,omitempty"`
	InstalledVersion string            `json:"installed_version,omitempty"`
	FixedVersion     string            `json:"fixed_version,omitempty"`
	FilePath         string            `json:"file_path,omitempty"`
	LineNumber       int               `json:"line_number,omitempty"`
	CommitSHA        string            `json:"commit_sha,omitempty"`
	RuleID           string            `json:"rule_id,omitempty"`
	SecretType       string            `json:"secret_type,omitempty"`
	Detail           map[string]string `json:"detail,omitempty"`
}

// Batch is the lotan.security.finding/v1 ingest envelope.
type Batch struct {
	Schema   string    `json:"schema"`
	Source   string    `json:"source,omitempty"`
	Repo     string    `json:"repo,omitempty"`
	Findings []Finding `json:"findings"`
}

var (
	sourceRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	fingerprintRE = regexp.MustCompile(`^[0-9a-f]{16}$`)
	commitRE      = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// checkText validates one free-form string: bounded, UTF-8, no control
// characters (tab excluded). The name is a field name, never a value.
func checkText(name, v string, limit int) error {
	return checkBounded(name, v, limit, false)
}

// checkMultiline is checkText for fields that may span lines: '\n' is
// allowed (ScrubText preserves it); every other control character is not.
func checkMultiline(name, v string, limit int) error {
	return checkBounded(name, v, limit, true)
}

func checkBounded(name, v string, limit int, multiline bool) error {
	if len(v) > limit {
		return invalid("%s exceeds %d bytes", name, limit)
	}
	if !utf8.ValidString(v) {
		return invalid("%s is not valid UTF-8", name)
	}
	for _, r := range v {
		if r == '\n' && multiline {
			continue
		}
		if r < 0x20 && r != '\t' || r == 0x7f || r >= 0x80 && r < 0xa0 {
			return invalid("%s contains control characters", name)
		}
	}
	return nil
}

// ValidateSource reports whether source names an ingest source.
func ValidateSource(source string) error {
	if !sourceRE.MatchString(source) {
		return invalid("source name")
	}
	if AssertNoRawSecret(source) != nil {
		return fmt.Errorf("%w in source", ErrRawSecret)
	}
	return nil
}

// Validate checks f against the strict schema: known enums, bounded
// control-free strings, a well-formed fingerprint and commit. It does not
// scrub; run ScrubFinding first and AssertFindingClean last.
func (f Finding) Validate() error {
	if f.Schema != "" && f.Schema != SchemaFinding {
		return invalid("schema")
	}
	if !f.Kind.Valid() {
		return invalid("kind")
	}
	if !f.Severity.Valid() {
		return invalid("severity")
	}
	if f.Status != "" && !f.Status.Valid() {
		return invalid("status")
	}
	if strings.TrimSpace(f.Title) == "" {
		return invalid("title is empty")
	}
	if err := checkText("title", f.Title, MaxTitleBytes); err != nil {
		return err
	}
	if f.Source != "" {
		if err := ValidateSource(f.Source); err != nil {
			return err
		}
	}
	if f.Fingerprint != "" && !fingerprintRE.MatchString(f.Fingerprint) {
		return invalid("fingerprint")
	}
	if f.CommitSHA != "" && !commitRE.MatchString(f.CommitSHA) {
		return invalid("commit_sha")
	}
	if f.LineNumber < 0 || f.LineNumber > 1<<31-1 {
		return invalid("line_number")
	}
	for name, v := range map[string]string{
		"repo": f.Repo, "external_id": f.ExternalID, "advisory_id": f.AdvisoryID,
		"package_name": f.PackageName, "ecosystem": f.Ecosystem,
		"installed_version": f.InstalledVersion, "fixed_version": f.FixedVersion,
		"file_path": f.FilePath, "rule_id": f.RuleID, "secret_type": f.SecretType,
	} {
		if err := checkText(name, v, MaxFieldBytes); err != nil {
			return err
		}
	}
	if len(f.Aliases) > MaxAliases {
		return invalid("too many aliases")
	}
	for _, a := range f.Aliases {
		if err := checkText("alias", a, MaxFieldBytes); err != nil {
			return err
		}
	}
	if len(f.Detail) > MaxDetailEntries {
		return invalid("too many detail entries")
	}
	for k, v := range f.Detail {
		if err := checkText("detail key", k, 64); err != nil {
			return err
		}
		if err := checkMultiline("detail value", v, MaxFieldBytes); err != nil {
			return err
		}
	}
	return nil
}

// checkRepo validates an envelope-level repo: bounded, control-free and free
// of credential signatures.
func checkRepo(repo string) error {
	if err := checkText("repo", repo, MaxFieldBytes); err != nil {
		return err
	}
	if AssertNoRawSecret(repo) != nil {
		return fmt.Errorf("%w in repo", ErrRawSecret)
	}
	return nil
}

// Validate checks the envelope and every finding in it.
func (b Batch) Validate() error {
	if b.Schema != SchemaFinding {
		return invalid("schema")
	}
	if b.Source != "" {
		if err := ValidateSource(b.Source); err != nil {
			return err
		}
	}
	if err := checkRepo(b.Repo); err != nil {
		return err
	}
	if len(b.Findings) > MaxFindingsPerBatch {
		return ErrTooManyFindings
	}
	for i, f := range b.Findings {
		if err := f.Validate(); err != nil {
			return fmt.Errorf("finding %d: %w", i, err)
		}
	}
	return nil
}

// Batches splits findings into MaxFindingsPerBatch-sized chunks, for
// parsers whose reports can exceed one batch.
func Batches(findings []Finding) [][]Finding {
	var out [][]Finding
	for len(findings) > MaxFindingsPerBatch {
		out = append(out, findings[:MaxFindingsPerBatch])
		findings = findings[MaxFindingsPerBatch:]
	}
	if len(findings) > 0 {
		out = append(out, findings)
	}
	return out
}

// strictDecode decodes exactly one JSON value into v, rejecting unknown
// fields and trailing data, after enforcing MaxIngestBytes. Decoder errors
// can quote input, so they are replaced with a generic one.
func strictDecode(data []byte, v any) error {
	if len(data) > MaxIngestBytes {
		return ErrTooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid("malformed JSON document")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return invalid("trailing data after JSON document")
	}
	return nil
}

// decodeBatchRaw strictly decodes and bounds the envelope without touching
// the findings.
func decodeBatchRaw(data []byte) (Batch, error) {
	var b Batch
	if err := strictDecode(data, &b); err != nil {
		return Batch{}, err
	}
	if b.Schema != SchemaFinding {
		return Batch{}, invalid("schema")
	}
	if len(b.Findings) > MaxFindingsPerBatch {
		return Batch{}, ErrTooManyFindings
	}
	return b, nil
}

// DecodeBatch strictly decodes a lotan.security.finding/v1 envelope:
// size-bounded, unknown fields rejected (a stray "secret" key fails the
// request rather than being stored), then every finding scrubbed,
// fingerprinted, validated and checked for raw secrets. Repo and Source
// default to the envelope's.
func DecodeBatch(data []byte) (Batch, error) {
	b, err := decodeBatchRaw(data)
	if err != nil {
		return Batch{}, err
	}
	if err := checkRepo(b.Repo); err != nil {
		return Batch{}, err
	}
	if b.Source != "" {
		if err := ValidateSource(b.Source); err != nil {
			return Batch{}, err
		}
	}
	for i := range b.Findings {
		f := &b.Findings[i]
		if f.Repo == "" {
			f.Repo = b.Repo
		}
		if f.Source == "" {
			f.Source = b.Source
		}
		if f.Source == "" {
			f.Source = SourceGeneric
		}
		out, err := finalize(*f)
		if err != nil {
			return Batch{}, fmt.Errorf("finding %d: %w", i, err)
		}
		*f = out
	}
	if err := b.Validate(); err != nil {
		return Batch{}, err
	}
	return b, nil
}

// Rotation backends and statuses (hub_security_rotations).
const (
	RotationBackendVaultLeaseRevoke = "vault_lease_revoke"
	RotationBackendVaultAppRole     = "vault_approle"
	RotationBackendVaultKVv2        = "vault_kv_v2"
	RotationBackendAdapter          = "adapter"

	RotationTriggerSecretLeak = "secret_leak"
	RotationTriggerScheduled  = "scheduled"
	RotationTriggerManual     = "manual"

	RotationPendingApproval = "pending_approval"
	RotationRunning         = "running"
	RotationSucceeded       = "succeeded"
	RotationFailed          = "failed"
	RotationRejected        = "rejected"
	RotationCooldownBlocked = "cooldown_blocked"
)

// Rotation is the lotan.security.rotation/v1 record of one credential
// rotation. It carries references (rule, target_ref) and never a credential.
type Rotation struct {
	Schema       string `json:"schema,omitempty"`
	RotationID   string `json:"rotation_id"`
	Repo         string `json:"repo,omitempty"`
	RuleName     string `json:"rule_name"`
	TriggerKind  string `json:"trigger_kind"`
	FindingID    string `json:"finding_id,omitempty"`
	ApprovalID   string `json:"approval_id,omitempty"`
	Backend      string `json:"backend"`
	TargetRef    string `json:"target_ref,omitempty"`
	Status       string `json:"status"`
	VerifyPassed *bool  `json:"verify_passed,omitempty"`
	Actor        string `json:"actor,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	StartedAt    string `json:"started_at,omitempty"`
	CompletedAt  string `json:"completed_at,omitempty"`
}

func oneOf(v string, set ...string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// Validate checks r against the strict rotation schema.
func (r Rotation) Validate() error {
	if r.Schema != "" && r.Schema != SchemaRotation {
		return invalid("schema")
	}
	if strings.TrimSpace(r.RotationID) == "" || strings.TrimSpace(r.RuleName) == "" {
		return invalid("rotation_id and rule_name are required")
	}
	if !oneOf(r.TriggerKind, RotationTriggerSecretLeak, RotationTriggerScheduled, RotationTriggerManual) {
		return invalid("trigger_kind")
	}
	if !oneOf(r.Backend, RotationBackendVaultLeaseRevoke, RotationBackendVaultAppRole, RotationBackendVaultKVv2, RotationBackendAdapter) {
		return invalid("backend")
	}
	if !oneOf(r.Status, RotationPendingApproval, RotationRunning, RotationSucceeded, RotationFailed, RotationRejected, RotationCooldownBlocked) {
		return invalid("status")
	}
	for name, v := range map[string]string{
		"rotation_id": r.RotationID, "repo": r.Repo, "rule_name": r.RuleName,
		"finding_id": r.FindingID, "approval_id": r.ApprovalID, "target_ref": r.TargetRef,
		"actor": r.Actor, "started_at": r.StartedAt, "completed_at": r.CompletedAt,
	} {
		if err := checkText(name, v, MaxFieldBytes); err != nil {
			return err
		}
	}
	return checkMultiline("error_message", r.ErrorMessage, MaxFieldBytes)
}

// ScrubRotation returns r with its free-text fields scrubbed.
func ScrubRotation(r Rotation) Rotation {
	l := func(v string) string { return ScrubLine(v, MaxFieldBytes) }
	r.Schema = SchemaRotation
	r.RotationID, r.Repo, r.RuleName = l(r.RotationID), l(r.Repo), l(r.RuleName)
	r.FindingID, r.ApprovalID = l(r.FindingID), l(r.ApprovalID)
	r.TargetRef, r.Actor = l(r.TargetRef), l(r.Actor)
	r.StartedAt, r.CompletedAt = l(r.StartedAt), l(r.CompletedAt)
	r.ErrorMessage = ScrubText(r.ErrorMessage, MaxFieldBytes)
	return r
}

// CLIReport is the lotan.security.cli/v1 output envelope of the
// `lotan security` subcommands.
type CLIReport struct {
	Schema    string         `json:"schema"`
	Command   string         `json:"command"`
	Repo      string         `json:"repo,omitempty"`
	Findings  []Finding      `json:"findings,omitempty"`
	Rotations []Rotation     `json:"rotations,omitempty"`
	Counts    map[string]int `json:"counts,omitempty"`
	Message   string         `json:"message,omitempty"`
}

// Validate checks the envelope and everything it embeds.
func (c CLIReport) Validate() error {
	if c.Schema != SchemaCLI {
		return invalid("schema")
	}
	if !oneOf(c.Command, "status", "list", "show", "record", "audit", "rotate") {
		return invalid("command")
	}
	if err := checkText("repo", c.Repo, MaxFieldBytes); err != nil {
		return err
	}
	if len(c.Findings) > MaxFindingsPerBatch {
		return ErrTooManyFindings
	}
	for _, f := range c.Findings {
		if err := f.Validate(); err != nil {
			return err
		}
	}
	for _, r := range c.Rotations {
		if err := r.Validate(); err != nil {
			return err
		}
	}
	return checkMultiline("message", c.Message, MaxFieldBytes)
}

// SupervisorReport is the lotan.supervisor.security/v1 projection printed by
// `lotan supervisor security --json`. It carries effective configuration
// facts only, never a secret value.
type SupervisorReport struct {
	Schema       string         `json:"schema"`
	Enabled      bool           `json:"enabled"`
	MinSeverity  Severity       `json:"min_severity,omitempty"`
	MaxOpenBeads int            `json:"max_open_beads,omitempty"`
	AutoRotate   bool           `json:"auto_rotate,omitempty"`
	AuditEnabled bool           `json:"audit_enabled,omitempty"`
	OpenFindings map[string]int `json:"open_findings,omitempty"`
}

// Validate checks the envelope.
func (s SupervisorReport) Validate() error {
	if s.Schema != SchemaSupervisor {
		return invalid("schema")
	}
	if s.MinSeverity != "" && !s.MinSeverity.Valid() {
		return invalid("min_severity")
	}
	if s.MaxOpenBeads < 0 {
		return invalid("max_open_beads")
	}
	return nil
}
