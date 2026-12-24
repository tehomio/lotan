package acceptance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
)

const (
	// MetadataKey is the epic bead metadata key storing the serialized State.
	MetadataKey = "acceptance_json"
	// StateSchemaV1 is the current schema_version for State.
	StateSchemaV1 = 1
	// ReportSchemaV1 is the required schema string for worker acceptance reports.
	ReportSchemaV1 = "lotan.epic.acceptance.report/v1"
	// LeaseReportPrefix prefixes compact report JSON carried in LeaseReport.Reason.
	LeaseReportPrefix = "acceptance-report-v1:"
	// MaxReportBytes caps accepted report payloads (64 KiB).
	MaxReportBytes = 64 * 1024
	// RoleAdmin is the only actor role permitted to waive the epic acceptance gate.
	RoleAdmin = "admin"
	// maxWaiverReasonBytes bounds waiver reason text length.
	maxWaiverReasonBytes = 1024
)

// Status is the lifecycle state of an epic's acceptance gate.
type Status string

const (
	StatusPending     Status = "pending"
	StatusRunning     Status = "running"
	StatusPassed      Status = "passed"
	StatusRemediating Status = "remediating"
	StatusEscalated   Status = "escalated"
	StatusWaived      Status = "waived"
)

// Stable block reasons returned on BlockedError.
const (
	ReasonMissing     = "acceptance_missing"
	ReasonRunning     = "acceptance_running"
	ReasonRemediating = "acceptance_remediating"
	ReasonStale       = "acceptance_stale"
	ReasonEscalated   = "acceptance_escalated"
)

// ErrAcceptanceBlocked is wrapped by BlockedError when CheckMergeGate refuses a merge.
var ErrAcceptanceBlocked = errors.New("epic acceptance gate blocked")

// BlockedError describes why CheckMergeGate refused an epic integration PR merge.
type BlockedError struct {
	Reason  string
	HeadSHA string
	Detail  string
}

func (e *BlockedError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("epic acceptance blocked (%s): %s", e.Reason, e.Detail)
	}
	return fmt.Sprintf("epic acceptance blocked (%s)", e.Reason)
}

func (e *BlockedError) Unwrap() error { return ErrAcceptanceBlocked }

// Waiver records a RoleAdmin waiver pinned to a specific head_sha.
type Waiver struct {
	HeadSHA   string `json:"head_sha"`
	Actor     string `json:"actor"`
	ActorRole string `json:"actor_role"`
	Reason    string `json:"reason"`
	WaivedAt  string `json:"waived_at"`
}

// State is the persisted acceptance gate record stored under MetadataKey in
// epic bead metadata.
type State struct {
	SchemaVersion     int      `json:"schema_version"`
	Status            Status   `json:"status"`
	HeadSHA           string   `json:"head_sha"`
	RoundsUsed        int      `json:"rounds_used"`
	MaxRounds         int      `json:"max_rounds"`
	UpdatedAt         string   `json:"updated_at"`
	LastReportSummary string   `json:"last_report_summary,omitempty"`
	RemediationBeads  []string `json:"remediation_beads,omitempty"`
	EscalationReason  string   `json:"escalation_reason,omitempty"`
	Waiver            *Waiver  `json:"waiver,omitempty"`
}

var sha40Pattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// IsValidSHA reports whether sha is a 40-character hexadecimal Git commit SHA.
func IsValidSHA(sha string) bool {
	return sha40Pattern.MatchString(sha)
}

func isValidStatus(s Status) bool {
	switch s {
	case StatusPending, StatusRunning, StatusPassed, StatusRemediating, StatusEscalated, StatusWaived:
		return true
	default:
		return false
	}
}

// ReadState decodes MetadataKey from rec.Metadata. It returns (nil, nil) when
// metadata or MetadataKey is absent or null, and fails closed on corrupt JSON
// or unsupported schema/status values.
func ReadState(rec beads.Record) (*State, error) {
	raw := bytes.TrimSpace(rec.Metadata)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] != '{' {
		return nil, fmt.Errorf("acceptance: bead metadata is not a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("acceptance: decode bead metadata: %w", err)
	}
	val, ok := obj[MetadataKey]
	if !ok {
		return nil, nil
	}
	val = bytes.TrimSpace(val)
	if len(val) == 0 || bytes.Equal(val, []byte("null")) {
		return nil, nil
	}
	if val[0] != '{' {
		return nil, fmt.Errorf("acceptance: %s is not a JSON object", MetadataKey)
	}
	var st State
	if err := json.Unmarshal(val, &st); err != nil {
		return nil, fmt.Errorf("acceptance: decode %s: %w", MetadataKey, err)
	}
	if st.SchemaVersion != StateSchemaV1 {
		return nil, fmt.Errorf("acceptance: unsupported schema_version %d", st.SchemaVersion)
	}
	if !isValidStatus(st.Status) {
		return nil, fmt.Errorf("acceptance: invalid status %q", st.Status)
	}
	if st.RoundsUsed < 0 || st.MaxRounds < 0 {
		return nil, fmt.Errorf("acceptance: negative round counters")
	}
	return &st, nil
}

// MergeMetadata writes st under MetadataKey in existing bead metadata while
// preserving sibling keys such as openspec_change, terminal_gate, and deploy_run.
func MergeMetadata(existing json.RawMessage, st State) (json.RawMessage, error) {
	if st.SchemaVersion == 0 {
		st.SchemaVersion = StateSchemaV1
	}
	if st.SchemaVersion != StateSchemaV1 {
		return nil, fmt.Errorf("acceptance: unsupported schema_version %d", st.SchemaVersion)
	}
	if !isValidStatus(st.Status) {
		return nil, fmt.Errorf("acceptance: invalid status %q", st.Status)
	}
	return beads.MergeMetadataJSON(existing, MetadataKey, st)
}

// SatisfiedFor reports whether s satisfies the acceptance gate for exact headSHA,
// either via a StatusPassed verdict for headSHA or a valid RoleAdmin waiver for headSHA.
func (s *State) SatisfiedFor(headSHA string) bool {
	if s == nil || !IsValidSHA(headSHA) {
		return false
	}
	if s.Status == StatusPassed && strings.EqualFold(s.HeadSHA, headSHA) {
		return true
	}
	if s.Waiver != nil &&
		strings.EqualFold(s.Waiver.HeadSHA, headSHA) &&
		strings.TrimSpace(s.Waiver.Reason) != "" &&
		strings.EqualFold(strings.TrimSpace(s.Waiver.ActorRole), RoleAdmin) {
		return true
	}
	return false
}

// NeedsRun reports whether an acceptance worker should be dispatched for tipSHA
// when no live acceptance lease exists. StatusRunning returns true so dropped
// leases are cleanly re-dispatched rather than stuck.
func (s *State) NeedsRun(tipSHA string) bool {
	if !IsValidSHA(tipSHA) {
		return false
	}
	if s == nil {
		return true
	}
	if s.SatisfiedFor(tipSHA) {
		return false
	}
	if !strings.EqualFold(s.HeadSHA, tipSHA) {
		return true
	}
	switch s.Status {
	case StatusPending, StatusRunning:
		return true
	case StatusRemediating, StatusEscalated:
		return false
	default:
		return true
	}
}

// ApplyWaiver produces a new State recording a RoleAdmin waiver pinned to headSHA.
func ApplyWaiver(prev *State, headSHA, actor, actorRole, reason string, now time.Time) (State, error) {
	if !IsValidSHA(headSHA) {
		return State{}, fmt.Errorf("acceptance: waiver head_sha must be a 40-hex commit SHA")
	}
	if !strings.EqualFold(strings.TrimSpace(actorRole), RoleAdmin) {
		return State{}, fmt.Errorf("acceptance: only %s role may waive epic acceptance", RoleAdmin)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return State{}, fmt.Errorf("acceptance: waiver actor is required")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return State{}, fmt.Errorf("acceptance: waiver reason is required")
	}
	if len(reason) > maxWaiverReasonBytes {
		return State{}, fmt.Errorf("acceptance: waiver reason exceeds %d bytes", maxWaiverReasonBytes)
	}
	ts := now.UTC().Format(time.RFC3339)
	sha := strings.ToLower(headSHA)
	next := State{
		SchemaVersion: StateSchemaV1,
		Status:        StatusWaived,
		HeadSHA:       sha,
		UpdatedAt:     ts,
		Waiver: &Waiver{
			HeadSHA:   sha,
			Actor:     actor,
			ActorRole: RoleAdmin,
			Reason:    reason,
			WaivedAt:  ts,
		},
	}
	if prev != nil {
		next.RoundsUsed = prev.RoundsUsed
		next.MaxRounds = prev.MaxRounds
		next.LastReportSummary = prev.LastReportSummary
		next.RemediationBeads = slices.Clone(prev.RemediationBeads)
	}
	return next, nil
}

// CheckMergeGate enforces the epic acceptance gate fail-closed for headSHA.
// It returns nil only when st satisfies headSHA, and otherwise returns a
// *BlockedError wrapping ErrAcceptanceBlocked with a stable Reason.
func CheckMergeGate(st *State, headSHA string) error {
	if !IsValidSHA(headSHA) {
		return &BlockedError{
			Reason:  ReasonMissing,
			HeadSHA: headSHA,
			Detail:  "missing or invalid 40-hex head_sha",
		}
	}
	if st != nil && st.SatisfiedFor(headSHA) {
		return nil
	}
	if st == nil {
		return &BlockedError{
			Reason:  ReasonMissing,
			HeadSHA: headSHA,
			Detail:  "no acceptance state recorded",
		}
	}
	if st.HeadSHA != "" && !strings.EqualFold(st.HeadSHA, headSHA) {
		return &BlockedError{
			Reason:  ReasonStale,
			HeadSHA: headSHA,
			Detail:  fmt.Sprintf("acceptance state is for %s, not %s", st.HeadSHA, headSHA),
		}
	}
	switch st.Status {
	case StatusRunning:
		return &BlockedError{Reason: ReasonRunning, HeadSHA: headSHA, Detail: "acceptance run in progress"}
	case StatusRemediating:
		return &BlockedError{Reason: ReasonRemediating, HeadSHA: headSHA, Detail: "remediation beads in progress"}
	case StatusEscalated:
		detail := st.EscalationReason
		if detail == "" {
			detail = "acceptance escalated for human review"
		}
		return &BlockedError{Reason: ReasonEscalated, HeadSHA: headSHA, Detail: detail}
	case StatusWaived:
		return &BlockedError{Reason: ReasonMissing, HeadSHA: headSHA, Detail: "waiver does not satisfy RoleAdmin head_sha pin"}
	default:
		return &BlockedError{Reason: ReasonMissing, HeadSHA: headSHA, Detail: "acceptance has not passed for head_sha"}
	}
}
