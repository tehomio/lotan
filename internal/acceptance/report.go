package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
)

// Report verdicts, check statuses, and gap severities.
const (
	VerdictPass = "pass"
	VerdictFail = "fail"

	CheckPass = "pass"
	CheckFail = "fail"
	CheckSkip = "skip"

	SeverityBlocking = "blocking"
	SeverityAdvisory = "advisory"
)

// validOwners lists recognized engineering and lifecycle personas for gap ownership.
var validOwners = map[string]struct{}{
	"junior-engineer":        {},
	"mid-engineer":           {},
	"senior-engineer":        {},
	"sdet":                   {},
	"plan-architect":         {},
	"architect":              {},
	"workflow-mechanic":      {},
	"release-mechanic":       {},
	"technical-writer":       {},
	"ux-designer":            {},
	"review-senior-engineer": {},
}

// CheckResult is one hermetic check executed by the acceptance worker.
type CheckResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// Gap is one spec, implementation, or verification finding reported by the acceptance worker.
type Gap struct {
	ID                 string   `json:"id"`
	Title              string   `json:"title"`
	Severity           string   `json:"severity"`
	Category           string   `json:"category"`
	Owner              string   `json:"owner,omitempty"`
	Summary            string   `json:"summary"`
	Labels             []string `json:"labels,omitempty"`
	SpecRefs           []string `json:"spec_refs,omitempty"`
	Files              []string `json:"files,omitempty"`
	AcceptanceCriteria []string `json:"acceptance_criteria,omitempty"`
}

// Report is the structured JSON manifest (`lotan.epic.acceptance.report/v1`)
// produced by an isolated epic acceptance worker.
type Report struct {
	Schema  string        `json:"schema"`
	EpicID  string        `json:"epic_id"`
	HeadSHA string        `json:"head_sha"`
	Verdict string        `json:"verdict"`
	Summary string        `json:"summary"`
	Checks  []CheckResult `json:"checks,omitempty"`
	Gaps    []Gap         `json:"gaps,omitempty"`
}

// ParseReport strictly validates a raw JSON report payload against schema,
// 64 KiB cap, expectedEpicID (when non-empty), expectedSHA (when non-empty),
// verdict consistency, and field constraints.
func ParseReport(raw []byte, expectedEpicID, expectedSHA string) (Report, error) {
	if len(raw) == 0 {
		return Report{}, fmt.Errorf("empty acceptance report")
	}
	if len(raw) > MaxReportBytes {
		return Report{}, fmt.Errorf("acceptance report exceeds %d bytes (%d)", MaxReportBytes, len(raw))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rep Report
	if err := dec.Decode(&rep); err != nil {
		return Report{}, fmt.Errorf("decode acceptance report: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Report{}, fmt.Errorf("trailing data after acceptance report JSON")
	}
	if err := rep.Validate(expectedEpicID, expectedSHA); err != nil {
		return Report{}, err
	}
	return rep, nil
}

// Validate enforces all structural and semantic invariants of Report.
func (r Report) Validate(expectedEpicID, expectedSHA string) error {
	if r.Schema != ReportSchemaV1 {
		return fmt.Errorf("unsupported report schema %q (want %q)", r.Schema, ReportSchemaV1)
	}
	if !beads.ValidID(r.EpicID) {
		return fmt.Errorf("invalid epic_id %q", r.EpicID)
	}
	if expectedEpicID != "" && r.EpicID != expectedEpicID {
		return fmt.Errorf("epic_id mismatch: got %q, want %q", r.EpicID, expectedEpicID)
	}
	if !IsValidSHA(r.HeadSHA) {
		return fmt.Errorf("invalid head_sha %q (want 40-hex)", r.HeadSHA)
	}
	if expectedSHA != "" && !strings.EqualFold(r.HeadSHA, expectedSHA) {
		return fmt.Errorf("head_sha mismatch: got %s, want %s", r.HeadSHA, expectedSHA)
	}
	if strings.TrimSpace(r.Summary) == "" {
		return fmt.Errorf("missing report summary")
	}
	if r.Verdict != VerdictPass && r.Verdict != VerdictFail {
		return fmt.Errorf("invalid verdict %q", r.Verdict)
	}

	failedChecks := 0
	for i, c := range r.Checks {
		if strings.TrimSpace(c.Name) == "" {
			return fmt.Errorf("check[%d]: empty name", i)
		}
		switch c.Status {
		case CheckPass, CheckSkip:
		case CheckFail:
			failedChecks++
		default:
			return fmt.Errorf("check[%d] (%s): invalid status %q", i, c.Name, c.Status)
		}
	}

	blockingGaps := 0
	for i, g := range r.Gaps {
		if strings.TrimSpace(g.ID) == "" {
			return fmt.Errorf("gap[%d]: empty id", i)
		}
		if strings.TrimSpace(g.Title) == "" {
			return fmt.Errorf("gap[%d] (%s): empty title", i, g.ID)
		}
		if strings.TrimSpace(g.Summary) == "" {
			return fmt.Errorf("gap[%d] (%s): empty summary", i, g.ID)
		}
		switch g.Severity {
		case SeverityBlocking:
			blockingGaps++
		case SeverityAdvisory:
		default:
			return fmt.Errorf("gap[%d] (%s): invalid severity %q", i, g.ID, g.Severity)
		}
		if owner := strings.TrimSpace(g.Owner); owner != "" {
			if _, ok := validOwners[owner]; !ok {
				return fmt.Errorf("gap[%d] (%s): invalid owner %q", i, g.ID, g.Owner)
			}
		}
	}

	if r.Verdict == VerdictPass && (blockingGaps > 0 || failedChecks > 0) {
		return fmt.Errorf("verdict %q conflicts with %d blocking gap(s) and %d failed check(s)", VerdictPass, blockingGaps, failedChecks)
	}
	if r.Verdict == VerdictFail && blockingGaps == 0 && failedChecks == 0 {
		return fmt.Errorf("verdict %q requires at least one blocking gap or failed check", VerdictFail)
	}
	return nil
}

// FormatLeaseReason compacts raw JSON and prefixes it with LeaseReportPrefix
// for transport inside LeaseReport.Reason.
func FormatLeaseReason(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", fmt.Errorf("empty acceptance report")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return "", fmt.Errorf("compact acceptance report: %w", err)
	}
	if compact.Len() > MaxReportBytes {
		return "", fmt.Errorf("acceptance report exceeds %d bytes (%d)", MaxReportBytes, compact.Len())
	}
	return LeaseReportPrefix + compact.String(), nil
}

// ParseLeaseReason extracts the raw report JSON from a LeaseReport.Reason
// carrying LeaseReportPrefix.
func ParseLeaseReason(reason string) ([]byte, bool) {
	if !strings.HasPrefix(reason, LeaseReportPrefix) {
		return nil, false
	}
	payload := strings.TrimPrefix(reason, LeaseReportPrefix)
	return []byte(payload), true
}
