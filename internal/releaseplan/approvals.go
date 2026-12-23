package releaseplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Approval kinds of the hub_approvals cards the release pipeline opens. They
// live here so the hub server, supervisor and CLI share one contract without
// importing each other.
const (
	// PlanApproveKind asks a RoleAdmin to admit a batchable or solo release plan.
	PlanApproveKind = "release-plan-approve"
	// PromoteKind asks a RoleAdmin to promote a qualified solo or major release.
	PromoteKind = "release-promote"
)

// PlanApprovalID returns the deterministic approval_id of a plan's
// release-plan-approve card: relplan-<sha256(repo|planID)[:16]>.
func PlanApprovalID(repo, planID string) string {
	return "relplan-" + digest(repo, planID)
}

// PromoteApprovalID returns the deterministic approval_id of a plan's
// release-promote card at one head SHA: relprom-<sha256(repo|planID|headSHA)[:16]>.
// A new head SHA yields a new id, so an approval never carries over to
// different content.
func PromoteApprovalID(repo, planID, headSHA string) string {
	return "relprom-" + digest(repo, planID, headSHA)
}

func digest(parts ...string) string {
	norm := make([]string, len(parts))
	for i, p := range parts {
		norm[i] = strings.ToLower(strings.TrimSpace(p))
	}
	sum := sha256.Sum256([]byte(strings.Join(norm, "\x00")))
	return hex.EncodeToString(sum[:])[:16]
}

// PlanApprovalDetails is the pinned JSON payload of a release-plan-approve card.
type PlanApprovalDetails struct {
	Repo          string   `json:"repo"`
	PlanID        string   `json:"plan_id"`
	TrainKind     string   `json:"train_kind"`
	RiskScore     int      `json:"risk_score"`
	RiskReasons   []string `json:"risk_reasons,omitempty"`
	Component     string   `json:"component,omitempty"`
	TargetVersion string   `json:"target_version,omitempty"`
	Items         []string `json:"items,omitempty"`
}

// PromoteApprovalDetails is the pinned JSON payload of a release-promote card.
// HeadSHA pins the exact commit whose attestation the operator approves.
type PromoteApprovalDetails struct {
	Repo          string `json:"repo"`
	PlanID        string `json:"plan_id"`
	HeadSHA       string `json:"head_sha"`
	TrainKind     string `json:"train_kind,omitempty"`
	RCTag         string `json:"rc_tag,omitempty"`
	Component     string `json:"component,omitempty"`
	TargetVersion string `json:"target_version,omitempty"`
}

// ParsePlanApprovalDetails decodes and validates a release-plan-approve
// payload, failing closed on a missing repo or plan_id or a train_kind that is
// not batchable or solo (a patch plan is auto-admitted and has no card).
func ParsePlanApprovalDetails(raw string) (PlanApprovalDetails, error) {
	var d PlanApprovalDetails
	if err := decodeObject(raw, "release-plan-approve", &d); err != nil {
		return PlanApprovalDetails{}, err
	}
	d.Repo, d.PlanID = strings.TrimSpace(d.Repo), strings.TrimSpace(d.PlanID)
	d.TrainKind = strings.ToLower(strings.TrimSpace(d.TrainKind))
	d.Component, d.TargetVersion = strings.TrimSpace(d.Component), strings.TrimSpace(d.TargetVersion)
	switch {
	case d.Repo == "":
		return PlanApprovalDetails{}, errors.New("release-plan-approve details missing repo")
	case d.PlanID == "":
		return PlanApprovalDetails{}, errors.New("release-plan-approve details missing plan_id")
	case d.TrainKind != TrainBatchable && d.TrainKind != TrainSolo:
		return PlanApprovalDetails{}, fmt.Errorf("release-plan-approve details has invalid train_kind %q", d.TrainKind)
	}
	return d, nil
}

// ParsePromoteApprovalDetails decodes and validates a release-promote payload,
// failing closed on a missing repo, plan_id or head_sha.
func ParsePromoteApprovalDetails(raw string) (PromoteApprovalDetails, error) {
	var d PromoteApprovalDetails
	if err := decodeObject(raw, "release-promote", &d); err != nil {
		return PromoteApprovalDetails{}, err
	}
	d.Repo, d.PlanID, d.HeadSHA = strings.TrimSpace(d.Repo), strings.TrimSpace(d.PlanID), strings.TrimSpace(d.HeadSHA)
	d.TrainKind = strings.ToLower(strings.TrimSpace(d.TrainKind))
	d.RCTag, d.Component, d.TargetVersion = strings.TrimSpace(d.RCTag), strings.TrimSpace(d.Component), strings.TrimSpace(d.TargetVersion)
	switch {
	case d.Repo == "":
		return PromoteApprovalDetails{}, errors.New("release-promote details missing repo")
	case d.PlanID == "":
		return PromoteApprovalDetails{}, errors.New("release-promote details missing plan_id")
	case d.HeadSHA == "":
		return PromoteApprovalDetails{}, errors.New("release-promote details missing head_sha")
	}
	return d, nil
}

func decodeObject(raw, kind string, into any) error {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return fmt.Errorf("%s details must be a JSON object", kind)
	}
	if err := json.Unmarshal([]byte(trimmed), into); err != nil {
		return fmt.Errorf("invalid %s details: %w", kind, err)
	}
	return nil
}
