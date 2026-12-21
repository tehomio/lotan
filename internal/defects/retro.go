package defects

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// Retro report limits.
const (
	// MaxRetroBytes caps a retro report body.
	MaxRetroBytes = 256 << 10
	// MaxSiblingFindings caps Retro.SiblingFindings.
	MaxSiblingFindings = 20
	// MaxGuardrailProposals caps Retro.GuardrailProposals.
	MaxGuardrailProposals = 10

	maxRetroText = 4 << 10
)

// EscapeStage is the SDLC stage an escaped defect slipped through.
type EscapeStage string

// The escape stages of hub_defect_retros.escape_stage.
const (
	StageSpecGap        EscapeStage = "spec-gap"
	StageOverMockedTest EscapeStage = "over-mocked-test"
	StageQAProbeMissed  EscapeStage = "qa-probe-missed"
	StageReviewMissed   EscapeStage = "review-missed"
	StageSoakMissed     EscapeStage = "soak-missed"
	StageEnvDrift       EscapeStage = "env-drift"
	StageUnknown        EscapeStage = "unknown"
)

// Valid reports whether s is a known stage.
func (s EscapeStage) Valid() bool {
	switch s {
	case StageSpecGap, StageOverMockedTest, StageQAProbeMissed, StageReviewMissed, StageSoakMissed, StageEnvDrift, StageUnknown:
		return true
	}
	return false
}

// SiblingFinding is a latent defect of the same vein found by the retro sweep.
type SiblingFinding struct {
	Fingerprint string `json:"fingerprint,omitempty"`
	File        string `json:"file"`
	Line        int    `json:"line,omitempty"`
	Symbol      string `json:"symbol,omitempty"`
	Summary     string `json:"summary"`
	Confidence  string `json:"confidence,omitempty"`
	BeadID      string `json:"bead_id,omitempty"`
}

// Retro is lotan.defect.retro/v1, the read-only escape retro report.
type Retro struct {
	Schema             string              `json:"schema"`
	DefectID           string              `json:"defect_id"`
	HubRepoID          string              `json:"hub_repo_id"`
	OriginEpic         string              `json:"origin_epic,omitempty"`
	OriginBead         string              `json:"origin_bead,omitempty"`
	OriginCommit       string              `json:"origin_commit,omitempty"`
	OriginConfidence   Confidence          `json:"origin_confidence"`
	EscapeStage        EscapeStage         `json:"escape_stage"`
	EscapeClass        string              `json:"escape_class,omitempty"`
	RootCauseSummary   string              `json:"root_cause_summary"`
	WhyMissed          string              `json:"why_missed,omitempty"`
	SiblingFindings    []SiblingFinding    `json:"sibling_findings,omitempty"`
	GuardrailProposals []GuardrailProposal `json:"guardrail_proposals,omitempty"`
	Tier2Eligible      bool                `json:"tier2_eligible"`
	Tier2TriggerReason string              `json:"tier2_trigger_reason,omitempty"`
}

// ParseRetro strictly decodes a retro report (unknown fields rejected, body
// capped at MaxRetroBytes), redacts every free-text field and validates it.
func ParseRetro(body []byte) (Retro, error) {
	if len(body) > MaxRetroBytes {
		return Retro{}, fmt.Errorf("retro body over %d bytes", MaxRetroBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var r Retro
	if err := dec.Decode(&r); err != nil {
		return Retro{}, fmt.Errorf("invalid retro JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Retro{}, errors.New("invalid retro JSON: trailing data")
	}
	if len(r.SiblingFindings) > MaxSiblingFindings {
		return Retro{}, fmt.Errorf("sibling_findings has %d entries, max %d", len(r.SiblingFindings), MaxSiblingFindings)
	}
	if len(r.GuardrailProposals) > MaxGuardrailProposals {
		return Retro{}, fmt.Errorf("guardrail_proposals has %d entries, max %d", len(r.GuardrailProposals), MaxGuardrailProposals)
	}
	r = r.sanitized()
	if err := r.Validate(); err != nil {
		return Retro{}, err
	}
	return r, nil
}

func (r Retro) sanitized() Retro {
	r.DefectID = sanitizeLine(r.DefectID, maxIDBytes)
	r.HubRepoID = sanitizeLine(r.HubRepoID, maxIDBytes)
	r.OriginEpic = sanitizeLine(r.OriginEpic, maxFieldBytes)
	r.OriginBead = sanitizeLine(r.OriginBead, maxFieldBytes)
	r.OriginCommit = sanitizeLine(r.OriginCommit, maxFieldBytes)
	r.EscapeClass = sanitizeLine(r.EscapeClass, maxFieldBytes)
	r.RootCauseSummary = sanitizeText(r.RootCauseSummary, maxRetroText)
	r.WhyMissed = sanitizeText(r.WhyMissed, maxRetroText)
	r.Tier2TriggerReason = sanitizeLine(r.Tier2TriggerReason, maxFieldBytes)
	sib := make([]SiblingFinding, len(r.SiblingFindings))
	for i, s := range r.SiblingFindings {
		s.Fingerprint = sanitizeLine(s.Fingerprint, maxFieldBytes)
		s.File = sanitizeLine(s.File, maxFieldBytes)
		s.Symbol = sanitizeLine(s.Symbol, maxFieldBytes)
		s.Summary = sanitizeText(s.Summary, maxRetroText)
		s.Confidence = sanitizeLine(s.Confidence, maxFieldBytes)
		s.BeadID = sanitizeLine(s.BeadID, maxIDBytes)
		sib[i] = s
	}
	r.SiblingFindings = nilIfEmpty(sib)
	props := make([]GuardrailProposal, len(r.GuardrailProposals))
	for i, p := range r.GuardrailProposals {
		p.TargetPath = sanitizeLine(p.TargetPath, maxFieldBytes)
		p.Rationale = sanitizeText(p.Rationale, maxRetroText)
		props[i] = p
	}
	r.GuardrailProposals = nilIfEmpty(props)
	return r
}

func nilIfEmpty[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

// Validate strictly checks a retro: schema, ids, enums, repo-relative guardrail
// targets and the Tier-2 invariants (a Tier-2 proposal needs tier2_eligible and
// a trigger reason).
func (r Retro) Validate() error {
	if r.Schema != RetroSchema {
		return fmt.Errorf("retro: schema %q, want %q", r.Schema, RetroSchema)
	}
	if r.DefectID == "" || r.HubRepoID == "" {
		return errors.New("retro: defect_id and hub_repo_id required")
	}
	if !r.OriginConfidence.Valid() {
		return fmt.Errorf("retro: invalid origin_confidence %q", r.OriginConfidence)
	}
	if !r.EscapeStage.Valid() {
		return fmt.Errorf("retro: invalid escape_stage %q", r.EscapeStage)
	}
	if strings.TrimSpace(r.RootCauseSummary) == "" {
		return errors.New("retro: root_cause_summary required")
	}
	if len(r.SiblingFindings) > MaxSiblingFindings {
		return fmt.Errorf("retro: sibling_findings has %d entries, max %d", len(r.SiblingFindings), MaxSiblingFindings)
	}
	if len(r.GuardrailProposals) > MaxGuardrailProposals {
		return fmt.Errorf("retro: guardrail_proposals has %d entries, max %d", len(r.GuardrailProposals), MaxGuardrailProposals)
	}
	if r.Tier2Eligible && r.Tier2TriggerReason == "" {
		return errors.New("retro: tier2_eligible requires tier2_trigger_reason")
	}
	for i, s := range r.SiblingFindings {
		if s.File == "" || s.Summary == "" {
			return fmt.Errorf("retro: sibling_findings[%d] needs file and summary", i)
		}
		if s.Fingerprint != "" && !ValidFingerprint(s.Fingerprint) {
			return fmt.Errorf("retro: sibling_findings[%d] fingerprint invalid", i)
		}
		if s.Line < 0 {
			return fmt.Errorf("retro: sibling_findings[%d] line negative", i)
		}
	}
	for i, p := range r.GuardrailProposals {
		if p.Tier != Tier1 && p.Tier != Tier2 {
			return fmt.Errorf("retro: guardrail_proposals[%d] tier %d invalid", i, p.Tier)
		}
		if !p.Kind.Valid() {
			return fmt.Errorf("retro: guardrail_proposals[%d] kind %q invalid", i, p.Kind)
		}
		if !repoRelative(p.TargetPath) {
			return fmt.Errorf("retro: guardrail_proposals[%d] target_path %q must be repo-relative", i, p.TargetPath)
		}
		if p.Rationale == "" {
			return fmt.Errorf("retro: guardrail_proposals[%d] rationale required", i)
		}
		if p.Tier == Tier2 && !r.Tier2Eligible {
			return fmt.Errorf("retro: guardrail_proposals[%d] is tier 2 but tier2_eligible is false", i)
		}
	}
	return nil
}

func repoRelative(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") || (len(p) > 1 && p[1] == ':') {
		return false
	}
	for _, seg := range strings.Split(path.Clean(p), "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}
