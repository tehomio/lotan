package webview

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
)

// PhaseResearchApproval is the phase the shachar-research formula's approval step reports first
// (`shachar report --phase research.approval`), held until publish reports research.publish.
const PhaseResearchApproval = "research.approval"

const (
	// offloadKeyField is the finding bead's metadata key offload_findings.py writes.
	offloadKeyField = "offload_key"
	// researchGate is the offload_key gate segment of a Research finding.
	researchGate = "research"
)

// ApprovalView is one Research run waiting at its approval step, with the
// open findings filed for its Research root. Every string is tracker or
// journal text passed through unescaped: the renderer escapes it.
type ApprovalView struct {
	RunID        string        `json:"run_id"`
	Root         string        `json:"root"`
	Title        string        `json:"title"`
	WaitingSince string        `json:"waiting_since"`
	Findings     []FindingView `json:"findings"`
}

// FindingView is one open finding bead of a Research root. Every string is
// tracker text passed through unescaped: the renderer escapes it.
type FindingView struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Severity string `json:"severity"`
	Status   string `json:"status"`
}

// FindingRoot is the Research root rec was filed as a finding for, else "".
// offload_findings.py writes metadata offload_key "<run-root>:<gate>:<finding id>";
// it is the only bead linkage to a Research root (finding beads are parented to
// intake epics, not the root). Only the research gate counts.
func FindingRoot(rec beads.Record) string {
	if len(rec.Metadata) == 0 {
		return ""
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil {
		return ""
	}
	raw, ok := meta[offloadKeyField]
	if !ok {
		return ""
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	parts := strings.SplitN(strings.TrimSpace(v), ":", 3)
	if len(parts) == 3 && parts[0] != "" && parts[1] == researchGate && parts[2] != "" {
		return parts[0]
	}
	return ""
}

// FindingRecords is the records whose FindingRoot is non-empty, in input
// order; never nil. web.Collector builds Inputs.ResearchFindings with it from
// the unfinished listing.
func FindingRecords(records []beads.Record) []beads.Record {
	out := []beads.Record{}
	for _, rec := range records {
		if FindingRoot(rec) != "" {
			out = append(out, rec)
		}
	}
	return out
}

// researchApprovals lists the fleet's active Research runs at the approval step,
// sorted by run id, each with its root's open findings (none when the tracker
// is unreadable or the root unknown). Never nil.
func (c composer) researchApprovals() []ApprovalView {
	out := []ApprovalView{}
	for _, r := range c.activeRuns {
		if !r.IsResearch() || r.Phase != PhaseResearchApproval {
			continue
		}
		root := ""
		if r.BeadID != "" {
			root = c.in.ResearchGoals[r.BeadID]
		}
		findings := []FindingView{}
		if c.trackerOK && root != "" {
			findings = findingsOf(c.in.ResearchFindings, root)
		}
		out = append(out, ApprovalView{
			RunID: r.RunID, Root: root, Title: r.Title, WaitingSince: waitingSince(r), Findings: findings,
		})
	}
	slices.SortStableFunc(out, func(a, b ApprovalView) int { return cmp.Compare(a.RunID, b.RunID) })
	return out
}

// findingsOf maps the not-closed findings of root, most severe first, then by
// id. It builds a new slice and never sorts records. Never nil.
func findingsOf(records []beads.Record, root string) []FindingView {
	out := []FindingView{}
	for _, rec := range records {
		if FindingRoot(rec) != root || norm(rec.Status) == beads.StatusClosed {
			continue
		}
		out = append(out, FindingView{ID: rec.ID, Title: rec.Title, Severity: findingSeverity(rec), Status: rec.Status})
	}
	slices.SortStableFunc(out, func(a, b FindingView) int {
		if d := cmp.Compare(severityRank(a.Severity), severityRank(b.Severity)); d != 0 {
			return d
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// severityRank orders severities critical, high, medium, low, then anything else.
func severityRank(s string) int {
	switch s {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	}
	return 4
}

// prioritySeverity maps a bead priority to the severity it stands for.
var prioritySeverity = map[int]string{0: "critical", 1: "high", 2: "medium", 3: "low"}

// findingSeverity is the first known `- severity:` line of rec's description,
// else the severity rec's priority stands for, else "".
func findingSeverity(rec beads.Record) string {
	for _, line := range strings.Split(rec.Description, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "- severity:"); ok {
			if s := norm(v); severityRank(s) < 4 {
				return s
			}
		}
	}
	if rec.Priority != nil {
		return prioritySeverity[*rec.Priority]
	}
	return ""
}

// waitingSince is when r started waiting for approval. RunState has no phase
// timestamp; the approval step asks via `shachar ask`, so the oldest
// unanswered question is when it started waiting. "" means the run is at
// approval but not asking.
func waitingSince(r model.RunState) string {
	if pending := r.PendingQuestions(); len(pending) > 0 {
		return pending[0].AskedAt
	}
	return ""
}
