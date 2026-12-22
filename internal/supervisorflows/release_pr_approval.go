package supervisorflows

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/supervisorforge"
)

// ReleasePRMergeApprovalKind is the hub_approvals kind for operator-approved
// Release Please PR merges.
const ReleasePRMergeApprovalKind = "release-pr-merge"

// ReleasePRApprovalDetails is the pinned JSON payload carried on a
// release-pr-merge approval card. HeadSHA pins the exact commit the operator
// approved; MergeMethod, Component, Version, BumpKind, URL and Gate describe
// the release for the card and its decision.
type ReleasePRApprovalDetails struct {
	Repo        string `json:"repo"`
	PRNumber    int    `json:"pr_number"`
	HeadSHA     string `json:"head_sha"`
	MergeMethod string `json:"merge_method"`
	Component   string `json:"component,omitempty"`
	Version     string `json:"version,omitempty"`
	BumpKind    string `json:"bump_kind,omitempty"`
	URL         string `json:"url,omitempty"`
	Gate        string `json:"gate,omitempty"`
}

// ParseReleasePRApprovalDetails decodes and validates the pinned payload of a
// release-pr-merge approval card, failing closed if repo, pr_number, head_sha
// or a valid merge_method is missing.
func ParseReleasePRApprovalDetails(raw string) (ReleasePRApprovalDetails, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return ReleasePRApprovalDetails{}, errors.New("release-pr approval details must be a JSON object")
	}
	var d ReleasePRApprovalDetails
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return ReleasePRApprovalDetails{}, fmt.Errorf("invalid release-pr approval details: %w", err)
	}
	d.Repo = strings.TrimSpace(d.Repo)
	d.HeadSHA = strings.TrimSpace(d.HeadSHA)
	d.MergeMethod = strings.TrimSpace(d.MergeMethod)
	d.Component = strings.TrimSpace(d.Component)
	d.Version = strings.TrimSpace(d.Version)
	d.BumpKind = strings.TrimSpace(d.BumpKind)
	d.URL = strings.TrimSpace(d.URL)
	d.Gate = strings.TrimSpace(d.Gate)
	if d.Repo == "" {
		return ReleasePRApprovalDetails{}, errors.New("release-pr approval details missing repo")
	}
	if d.PRNumber <= 0 {
		return ReleasePRApprovalDetails{}, errors.New("release-pr approval details missing valid pr_number")
	}
	if d.HeadSHA == "" {
		return ReleasePRApprovalDetails{}, errors.New("release-pr approval details missing head_sha")
	}
	switch supervisorforge.MergeMethod(d.MergeMethod) {
	case supervisorforge.MergeSquash, supervisorforge.MergeMerge, supervisorforge.MergeRebase:
	default:
		return ReleasePRApprovalDetails{}, fmt.Errorf("release-pr approval details has invalid merge_method %q", d.MergeMethod)
	}
	return d, nil
}

// ReleasePRApprovalID returns the deterministic approval_id for one Release
// Please PR at a specific head SHA. A new head SHA yields a new id, so an
// approval never carries over to different content.
func ReleasePRApprovalID(repo string, prNumber int, headSHA string) string {
	sum := sha256.Sum256([]byte(
		strings.ToLower(strings.TrimSpace(repo)) + "\x00" +
			strconv.Itoa(prNumber) + "\x00" +
			strings.ToLower(strings.TrimSpace(headSHA)),
	))
	return fmt.Sprintf("release-pr-merge-%d-%s", prNumber, hex.EncodeToString(sum[:6]))
}
