package releaseplan

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/releasetrain"
)

// ReadinessSchemaV1 is the schema id of a release readiness attestation.
const ReadinessSchemaV1 = "lotan.release.readiness/v1"

// SandboxReportSchemaV1 is the schema id of a lotan-rc-sandbox.sh report.
const SandboxReportSchemaV1 = "lotan.release.sandbox/v1"

// Qualification statuses (hub_release_qualifications.status).
const (
	StatusQueued     = "queued"
	StatusRunning    = "running"
	StatusPassed     = "passed"
	StatusFailed     = "failed"
	StatusWaived     = "waived"
	StatusSuperseded = "superseded"
)

// WaiverRoleAdmin is the only role whose waiver satisfies an attestation.
const WaiverRoleAdmin = "admin"

// Readiness is the lotan.release.readiness/v1 document an RC qualification run
// emits. HeadSHA pins the exact commit it vouches for.
type Readiness struct {
	Schema           string  `json:"schema"`
	HeadSHA          string  `json:"head_sha"`
	RCTag            string  `json:"rc_tag,omitempty"`
	PlanID           string  `json:"plan_id,omitempty"`
	Component        string  `json:"component,omitempty"`
	Cycle            int     `json:"cycle"`
	Layer1           string  `json:"layer1"`
	Layer1DurationMS int64   `json:"layer1_duration_ms,omitempty"`
	Layer2           string  `json:"layer2"`
	Layer2DurationMS int64   `json:"layer2_duration_ms,omitempty"`
	Staging          string  `json:"staging,omitempty"`
	GoldenTierA      string  `json:"golden_tier_a"`
	GoldenTierB      string  `json:"golden_tier_b"`
	GoldenCostUSD    float64 `json:"golden_cost_usd,omitempty"`
	DatabaseRollback string  `json:"database_rollback,omitempty"`
	WorkflowRunID    int64   `json:"workflow_run_id,omitempty"`
	RunAttempt       int     `json:"run_attempt,omitempty"`
	// Verdict is StatusPassed or StatusFailed.
	Verdict string `json:"verdict"`
}

// ParseReadiness decodes and validates a readiness document, failing closed on
// an unknown field, a wrong schema, a missing head_sha, a cycle below 1, or a
// verdict other than "passed" or "failed".
func ParseReadiness(raw []byte) (Readiness, error) {
	var r Readiness
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Readiness{}, fmt.Errorf("invalid readiness document: %w", err)
	}
	r.HeadSHA = strings.TrimSpace(r.HeadSHA)
	switch {
	case r.Schema != ReadinessSchemaV1:
		return Readiness{}, fmt.Errorf("readiness schema %q, want %q", r.Schema, ReadinessSchemaV1)
	case r.HeadSHA == "":
		return Readiness{}, errors.New("readiness document missing head_sha")
	case r.Cycle < 1:
		return Readiness{}, errors.New("readiness document cycle must be >= 1")
	case r.Verdict != StatusPassed && r.Verdict != StatusFailed:
		return Readiness{}, fmt.Errorf("readiness verdict %q, want %q or %q", r.Verdict, StatusPassed, StatusFailed)
	}
	return r, nil
}

// SandboxStage is one stage entry in a lotan.release.sandbox/v1 report.
type SandboxStage struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail"`
}

// SandboxReport is the lotan.release.sandbox/v1 document emitted by
// lotan-rc-sandbox.sh, along with derived fields for qualification ingestion.
type SandboxReport struct {
	Schema           string         `json:"schema"`
	RCVersion        string         `json:"rc_version"`
	HeadSHA          string         `json:"head_sha"`
	PrevVersion      string         `json:"prev_version"`
	Complete         bool           `json:"complete"`
	Verdict          string         `json:"verdict"`
	DatabaseRollback string         `json:"database_rollback"`
	ElapsedS         int            `json:"elapsed_s"`
	BudgetS          int            `json:"budget_s"`
	Stages           []SandboxStage `json:"stages"`

	// Derived fields populated by ParseSandboxReport.
	RCTag       string `json:"-"`
	GoldenTierA string `json:"-"`
}

// ParseSandboxReport decodes and validates a lotan.release.sandbox/v1 report.
// It normalizes DatabaseRollback ("proven" iff "proven", else "unproven") and
// derives RCTag ("v" + rc_version without duplicate prefix) and GoldenTierA
// (from the stages[] entry named "golden_tier_a").
func ParseSandboxReport(raw []byte) (SandboxReport, error) {
	var r SandboxReport
	if err := json.Unmarshal(raw, &r); err != nil {
		return SandboxReport{}, fmt.Errorf("invalid sandbox report: %w", err)
	}
	if r.Schema != SandboxReportSchemaV1 {
		return SandboxReport{}, fmt.Errorf("sandbox report schema %q, want %q", r.Schema, SandboxReportSchemaV1)
	}
	r.HeadSHA = strings.TrimSpace(r.HeadSHA)
	if r.HeadSHA == "" {
		return SandboxReport{}, errors.New("sandbox report missing head_sha")
	}
	r.Verdict = strings.TrimSpace(r.Verdict)
	switch r.Verdict {
	case StatusPassed, StatusFailed, "partial":
	default:
		return SandboxReport{}, fmt.Errorf("sandbox report verdict %q, want passed, failed, or partial", r.Verdict)
	}
	r.RCVersion = strings.TrimSpace(r.RCVersion)
	if r.RCVersion != "" {
		r.RCTag = "v" + strings.TrimPrefix(r.RCVersion, "v")
	}
	if strings.TrimSpace(r.DatabaseRollback) == "proven" {
		r.DatabaseRollback = "proven"
	} else {
		r.DatabaseRollback = "unproven"
	}
	for _, st := range r.Stages {
		if st.Name == "golden_tier_a" {
			r.GoldenTierA = strings.TrimSpace(st.Status)
			break
		}
	}
	return r, nil
}

// Qualification is the part of a recorded RC qualification an attestation
// decision needs.
type Qualification struct {
	HeadSHA      string
	Status       string
	WaiverRole   string
	WaiverReason string
}

// AttestationSatisfied reports whether q vouches for exactly headSHA: the head
// SHAs match (case-insensitively, never empty) and the status is passed, or
// waived by an admin with a non-blank reason. Anything else, including a
// superseded row or a different head, is not satisfied.
func AttestationSatisfied(q Qualification, headSHA string) bool {
	want, have := strings.TrimSpace(headSHA), strings.TrimSpace(q.HeadSHA)
	if want == "" || !strings.EqualFold(have, want) {
		return false
	}
	switch q.Status {
	case StatusPassed:
		return true
	case StatusWaived:
		return q.WaiverRole == WaiverRoleAdmin && strings.TrimSpace(q.WaiverReason) != ""
	}
	return false
}

// AdminWaived reports whether q is an admin waiver (waived by an admin with a
// non-blank reason). An admin waiver holds for its exact head_sha until an
// admin changes it: a later non-admin row for the same head is recorded but
// does not shadow it.
func AdminWaived(q Qualification) bool {
	return q.Status == StatusWaived && q.WaiverRole == WaiverRoleAdmin && strings.TrimSpace(q.WaiverReason) != ""
}

// NewReadinessGate builds the releasetrain gate CheckMerge enforces from the
// latest recorded qualification for a Release Please PR's head SHA (nil when
// none). The gate carries an attested head and status only when
// AttestationSatisfied holds for headSHA, so a stale or unauthorized waiver can
// never open it.
func NewReadinessGate(q *Qualification, headSHA string, promotionRequired, promotionApproved bool) *releasetrain.ReadinessGate {
	g := &releasetrain.ReadinessGate{
		Required:          true,
		PromotionRequired: promotionRequired,
		PromotionApproved: promotionApproved,
	}
	if q != nil && AttestationSatisfied(*q, headSHA) {
		g.AttestedHeadSHA, g.Status = q.HeadSHA, q.Status
	}
	return g
}

// NewBaseReadinessGate builds a releasetrain readiness gate pinned to prHeadSHA
// when q satisfies verifiedBaseSHA (for a Release Please PR whose base commit
// on main was qualified and whose diff was verified to touch only manifest and
// changelog).
func NewBaseReadinessGate(q *Qualification, prHeadSHA, verifiedBaseSHA string, promotionRequired, promotionApproved bool) *releasetrain.ReadinessGate {
	g := &releasetrain.ReadinessGate{
		Required:          true,
		PromotionRequired: promotionRequired,
		PromotionApproved: promotionApproved,
	}
	prHead := strings.TrimSpace(prHeadSHA)
	if q != nil && prHead != "" && AttestationSatisfied(*q, verifiedBaseSHA) {
		g.AttestedHeadSHA, g.Status = prHead, q.Status
	}
	return g
}
