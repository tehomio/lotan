// Package defects is the pure-Go core of the closed-loop escaped-defect flow:
// the canonical lotan.defect.event/v1 wire contract, vendor webhook mappers,
// deterministic fingerprinting, the four circuit breakers, sanitized worker
// evidence, the escape retro report and Tier-2 guardrail eligibility.
//
// Everything here is a pure function over explicit inputs: no clocks, no IO,
// no randomness. Callers inject time and delivery identifiers. Every free-text
// field that crosses the ingest boundary is control-scrubbed and
// secret/PII-redacted synchronously before it can reach a store, a bead, an
// evidence bundle or a wake prompt.
package defects

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Schema identifiers of the four defect documents.
const (
	EventSchema    = "lotan.defect.event/v1"
	OriginSchema   = "lotan.defect.origin/v1"
	EvidenceSchema = "lotan.defect.evidence/v1"
	RetroSchema    = "lotan.defect.retro/v1"
)

// Size and shape limits of lotan.defect.event/v1.
const (
	// MaxBodyBytes caps one webhook request body (HTTP 413 above it).
	MaxBodyBytes = 1 << 20
	// MaxBatchEvents caps the events one delivery may carry.
	MaxBatchEvents = 100
	// MaxStackFrames caps Event.StackTrace.
	MaxStackFrames = 32
	// MaxAttributes caps Event.Attributes.
	MaxAttributes = 32
	// MaxTitleBytes caps Event.Title.
	MaxTitleBytes = 256
	// MaxMessageBytes caps Event.Message.
	MaxMessageBytes = 4 << 10

	maxIDBytes        = 128
	maxFieldBytes     = 256
	maxFrameBytes     = 512
	maxURLBytes       = 2048
	maxAttrKeyBytes   = 64
	maxAttrValueBytes = 512
)

// Bead labels the defects flow writes.
const (
	LabelDefect             = "defect"
	LabelReproRequired      = "defect:repro-required"
	LabelFingerprintPrefix  = "defect-fp:"
	LabelNeedsHuman         = "needs-human"
	LabelLegacyUnattributed = "legacy-unattributed"
	LabelGateReadyPR        = "gate:ready-pr"
	LabelGuardrailTier2     = "guardrail:tier2"
)

// OriginMetadataKey is the bead metadata key a lotan.defect.origin/v1
// attribution is recorded under.
const OriginMetadataKey = "defect_origin"

// Wake kinds and suppression reasons the breakers emit.
const (
	WakeStormPaused    = "defect-storm-paused"
	WakeOscillation    = "defect-oscillation"
	WakeRollbackFailed = "defect-rollback-failed"
	WakeRetroDue       = "defect-retro-due"
	ReasonCapReached   = "defect-cap-reached"
)

// SourceKind names the mapper that produced an Event.
type SourceKind string

// The ten source kinds.
const (
	SourceGrafana      SourceKind = "grafana"
	SourceAlertmanager SourceKind = "alertmanager"
	SourceSentry       SourceKind = "sentry"
	SourceGlitchTip    SourceKind = "glitchtip"
	SourceOTel         SourceKind = "otel"
	SourceLoki         SourceKind = "loki"
	SourceK8s          SourceKind = "k8s"
	SourceGitRevert    SourceKind = "git-revert"
	SourceQAProbe      SourceKind = "qa-probe"
	SourceGeneric      SourceKind = "generic"
)

var sourceKinds = []SourceKind{
	SourceGrafana, SourceAlertmanager, SourceSentry, SourceGlitchTip, SourceOTel,
	SourceLoki, SourceK8s, SourceGitRevert, SourceQAProbe, SourceGeneric,
}

// SourceKinds returns every supported source kind.
func SourceKinds() []SourceKind { return append([]SourceKind(nil), sourceKinds...) }

// ParseSourceKind returns the SourceKind named by s.
func ParseSourceKind(s string) (SourceKind, bool) {
	for _, k := range sourceKinds {
		if string(k) == s {
			return k, true
		}
	}
	return "", false
}

// Severity is a defect priority, p0 (outage) to p4 (noise).
type Severity string

// The five severities.
const (
	SeverityP0 Severity = "p0"
	SeverityP1 Severity = "p1"
	SeverityP2 Severity = "p2"
	SeverityP3 Severity = "p3"
	SeverityP4 Severity = "p4"
)

// Valid reports whether s is p0..p4.
func (s Severity) Valid() bool {
	switch s {
	case SeverityP0, SeverityP1, SeverityP2, SeverityP3, SeverityP4:
		return true
	}
	return false
}

// State is the firing state of an event.
type State string

// The two event states.
const (
	StateFiring   State = "firing"
	StateResolved State = "resolved"
)

// DefectStatus is the lifecycle status of a stored defect.
type DefectStatus string

// The defect statuses of hub_defects.status.
const (
	DefectOpen           DefectStatus = "open"
	DefectRemediating    DefectStatus = "remediating"
	DefectFixed          DefectStatus = "fixed"
	DefectSoaking        DefectStatus = "soaking"
	DefectResolved       DefectStatus = "resolved"
	DefectUnreproducible DefectStatus = "unreproducible"
	DefectOscillating    DefectStatus = "oscillating"
	DefectSuppressed     DefectStatus = "suppressed"
)

// SoakStatus is the status of a deploy soak window.
type SoakStatus string

// The soak statuses of hub_deploy_soaks.status.
const (
	SoakVerifying      SoakStatus = "verifying"
	SoakSoaking        SoakStatus = "soaking"
	SoakHealthy        SoakStatus = "healthy"
	SoakRolledBack     SoakStatus = "rolled_back"
	SoakRollbackFailed SoakStatus = "rollback_failed"
)

// Confidence is the attribution confidence of an Origin.
type Confidence string

// The origin confidences.
const (
	ConfidenceImmediate  Confidence = "immediate"
	ConfidenceCorrelated Confidence = "correlated"
	ConfidenceConfirmed  Confidence = "confirmed"
	ConfidenceLegacy     Confidence = "legacy-unattributed"
)

// Valid reports whether c is a known confidence.
func (c Confidence) Valid() bool {
	switch c {
	case ConfidenceImmediate, ConfidenceCorrelated, ConfidenceConfirmed, ConfidenceLegacy:
		return true
	}
	return false
}

// Event is lotan.defect.event/v1, the canonical normalized runtime defect.
type Event struct {
	Schema         string         `json:"schema"`
	EventID        string         `json:"event_id"`
	Source         string         `json:"source"`
	SourceKind     SourceKind     `json:"source_kind"`
	Repo           string         `json:"repo,omitempty"`
	Service        string         `json:"service,omitempty"`
	Environment    string         `json:"environment,omitempty"`
	Severity       Severity       `json:"severity"`
	State          State          `json:"state"`
	Title          string         `json:"title"`
	ErrorClass     string         `json:"error_class,omitempty"`
	TopFrame       string         `json:"top_frame,omitempty"`
	Fingerprint    string         `json:"fingerprint"`
	DeploySHA      string         `json:"deploy_sha,omitempty"`
	ReleaseVersion string         `json:"release_version,omitempty"`
	OccurredAt     time.Time      `json:"occurred_at"`
	Message        string         `json:"message,omitempty"`
	StackTrace     []string       `json:"stack_trace,omitempty"`
	Attributes     map[string]any `json:"attributes,omitempty"`
	URL            string         `json:"url,omitempty"`
}

// Origin is lotan.defect.origin/v1, the originating-epic attribution stored
// as metadata.defect_origin on a defect bead.
type Origin struct {
	Schema           string     `json:"schema"`
	OriginEpic       string     `json:"origin_epic,omitempty"`
	OriginBead       string     `json:"origin_bead,omitempty"`
	OriginCommit     string     `json:"origin_commit,omitempty"`
	OriginConfidence Confidence `json:"origin_confidence"`
}

// Validate checks the origin: a known confidence, an epic or bead for any
// attributed confidence, and the exact commit for the legacy fallback.
func (o Origin) Validate() error {
	if o.Schema != OriginSchema {
		return fmt.Errorf("origin: schema %q, want %q", o.Schema, OriginSchema)
	}
	if !o.OriginConfidence.Valid() {
		return fmt.Errorf("origin: invalid origin_confidence %q", o.OriginConfidence)
	}
	for name, v := range map[string]string{"origin_epic": o.OriginEpic, "origin_bead": o.OriginBead, "origin_commit": o.OriginCommit} {
		if err := checkText(name, v, maxFieldBytes, false); err != nil {
			return fmt.Errorf("origin: %w", err)
		}
	}
	if o.OriginConfidence == ConfidenceLegacy {
		if o.OriginCommit == "" {
			return errors.New("origin: legacy-unattributed requires origin_commit")
		}
		return nil
	}
	if o.OriginEpic == "" && o.OriginBead == "" {
		return fmt.Errorf("origin: %s requires origin_epic or origin_bead", o.OriginConfidence)
	}
	return nil
}

// Labels returns the bead labels an origin implies.
func (o Origin) Labels() []string {
	if o.OriginConfidence == ConfidenceLegacy {
		return []string{LabelLegacyUnattributed}
	}
	return nil
}

// Sentinel errors of the size validators; HTTP callers map ErrBodyTooLarge to
// 413 and the rest to 400.
var (
	ErrBodyTooLarge  = errors.New("defects: body over 1 MiB")
	ErrBatchTooLarge = errors.New("defects: more than 100 events in one batch")
	ErrEmptyBatch    = errors.New("defects: no events")
)

// ValidateBodySize rejects a request body over MaxBodyBytes.
func ValidateBodySize(n int) error {
	if n > MaxBodyBytes {
		return ErrBodyTooLarge
	}
	return nil
}

// ValidateBatch rejects an empty batch or one over MaxBatchEvents events and
// validates every event.
func ValidateBatch(events []Event) error {
	if len(events) == 0 {
		return ErrEmptyBatch
	}
	if len(events) > MaxBatchEvents {
		return ErrBatchTooLarge
	}
	for i := range events {
		if err := events[i].Validate(); err != nil {
			return fmt.Errorf("events[%d]: %w", i, err)
		}
	}
	return nil
}

var (
	fingerprintRE = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sourceNameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

// ValidFingerprint reports whether fp is a 16-hex defect fingerprint.
func ValidFingerprint(fp string) bool { return fingerprintRE.MatchString(fp) }

// Validate strictly checks a complete event: schema, enums, required fields,
// every size limit, control-free text and a credential-free http(s) URL.
func (e Event) Validate() error {
	if e.Schema != EventSchema {
		return fmt.Errorf("schema %q, want %q", e.Schema, EventSchema)
	}
	if e.EventID == "" {
		return errors.New("event_id required")
	}
	if !sourceNameRE.MatchString(e.Source) {
		return fmt.Errorf("source %q invalid", e.Source)
	}
	if _, ok := ParseSourceKind(string(e.SourceKind)); !ok {
		return fmt.Errorf("source_kind %q invalid", e.SourceKind)
	}
	if !e.Severity.Valid() {
		return fmt.Errorf("severity %q invalid", e.Severity)
	}
	if e.State != StateFiring && e.State != StateResolved {
		return fmt.Errorf("state %q invalid", e.State)
	}
	if !ValidFingerprint(e.Fingerprint) {
		return fmt.Errorf("fingerprint %q is not 16 lowercase hex", e.Fingerprint)
	}
	if e.OccurredAt.IsZero() {
		return errors.New("occurred_at required")
	}
	if y := e.OccurredAt.UTC().Year(); y < 1 || y > 9999 {
		return errors.New("occurred_at outside year 1..9999")
	}
	if strings.TrimSpace(e.Title) == "" {
		return errors.New("title required")
	}
	return e.checkSizes()
}

// checkSizes enforces every length, count and character limit.
func (e Event) checkSizes() error { return e.check(true) }

// check enforces the length and count limits and, when chars is set, the
// control-free UTF-8 text rule. The size-only form runs on raw generic input
// before sanitization so oversize documents are rejected rather than truncated.
func (e Event) check(chars bool) error {
	text := func(name, s string, max int, multiline bool) error {
		if len(s) > max {
			return fmt.Errorf("%s is %d bytes, max %d", name, len(s), max)
		}
		if chars {
			return checkChars(name, s, multiline)
		}
		return nil
	}
	if err := text("event_id", e.EventID, maxIDBytes, false); err != nil {
		return err
	}
	if err := text("title", e.Title, MaxTitleBytes, false); err != nil {
		return err
	}
	if err := text("message", e.Message, MaxMessageBytes, true); err != nil {
		return err
	}
	for _, f := range []struct{ name, v string }{
		{"repo", e.Repo}, {"service", e.Service}, {"environment", e.Environment},
		{"error_class", e.ErrorClass}, {"top_frame", e.TopFrame},
		{"deploy_sha", e.DeploySHA}, {"release_version", e.ReleaseVersion},
	} {
		if err := text(f.name, f.v, maxFieldBytes, false); err != nil {
			return err
		}
	}
	if len(e.StackTrace) > MaxStackFrames {
		return fmt.Errorf("stack_trace has %d frames, max %d", len(e.StackTrace), MaxStackFrames)
	}
	for i, f := range e.StackTrace {
		if err := text(fmt.Sprintf("stack_trace[%d]", i), f, maxFrameBytes, false); err != nil {
			return err
		}
	}
	if len(e.Attributes) > MaxAttributes {
		return fmt.Errorf("attributes has %d entries, max %d", len(e.Attributes), MaxAttributes)
	}
	for k, v := range e.Attributes {
		if k == "" {
			return errors.New("attributes key empty")
		}
		if err := text("attributes key", k, maxAttrKeyBytes, false); err != nil {
			return err
		}
		switch x := v.(type) {
		case string:
			if err := text("attributes."+k, x, maxAttrValueBytes, false); err != nil {
				return err
			}
		case bool, float64, float32, int, int32, int64, uint, uint32, uint64:
		default:
			return fmt.Errorf("attributes.%s must be a scalar, got %T", k, v)
		}
	}
	if len(e.URL) > maxURLBytes {
		return fmt.Errorf("url is %d bytes, max %d", len(e.URL), maxURLBytes)
	}
	if !chars {
		return nil
	}
	return checkURL(e.URL)
}

// checkText rejects over-long, non-UTF-8 and control-bearing text; multiline
// permits newline and tab.
func checkText(name, s string, max int, multiline bool) error {
	if len(s) > max {
		return fmt.Errorf("%s is %d bytes, max %d", name, len(s), max)
	}
	return checkChars(name, s, multiline)
}

func checkChars(name, s string, multiline bool) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", name)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if multiline && (r == '\n' || r == '\t') {
				continue
			}
			return fmt.Errorf("%s contains a control character", name)
		}
	}
	return nil
}

func checkURL(raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > maxURLBytes {
		return fmt.Errorf("url is %d bytes, max %d", len(raw), maxURLBytes)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("url must be an absolute http(s) URL")
	}
	if u.User != nil {
		return errors.New("url must not carry credentials")
	}
	return checkChars("url", raw, false)
}
