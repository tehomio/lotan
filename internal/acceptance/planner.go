package acceptance

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// DedupMarkerPrefix prefixes the canonical deduplication line embedded in
	// remediation bead descriptions so retries never file duplicate beads.
	DedupMarkerPrefix = "acceptance-dedup: "
	// RemediationLabel is attached to every child bead filed by acceptance remediation.
	RemediationLabel = "acceptance-remediation"
)

// Action is the outcome decided by Evaluate.
type Action string

const (
	ActionPass      Action = "pass"
	ActionRemediate Action = "remediate"
	ActionEscalate  Action = "escalate"
)

// RemediationSpec describes one deduplicated child bead to create under an epic.
type RemediationSpec struct {
	GapID       string
	DedupKey    string
	Title       string
	Description string
	Labels      []string
	Priority    int
	Owner       string
}

// Decision is the result of evaluating an acceptance worker report against the
// previous state, round cap, and unattended guardrails.
type Decision struct {
	Action       Action
	NextState    State
	Remediations []RemediationSpec
	Reason       string
}

var nonTokenChars = regexp.MustCompile(`[^a-z0-9._-]+`)

// DedupKey builds the canonical deduplication token
// `acceptance:<epic>:<short-sha>:<gap-id>`.
func DedupKey(epicID, headSHA, gapID string) string {
	shortSHA := strings.ToLower(strings.TrimSpace(headSHA))
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	cleanGap := sanitizeToken(gapID)
	if cleanGap == "" {
		cleanGap = "gap"
	}
	return fmt.Sprintf("acceptance:%s:%s:%s", strings.TrimSpace(epicID), shortSHA, cleanGap)
}

// DedupLine returns the canonical marker line embedded in remediation descriptions.
func DedupLine(dedupKey string) string {
	return DedupMarkerPrefix + dedupKey
}

// HasDedupKey reports whether description already contains the canonical marker
// line for dedupKey.
func HasDedupKey(description, dedupKey string) bool {
	if dedupKey == "" {
		return false
	}
	target := DedupLine(dedupKey)
	for line := range strings.Lines(description) {
		if strings.TrimSpace(line) == target {
			return true
		}
	}
	return false
}

// Evaluate validates rawReport against expectedSHA, enforces guardrails
// (spec-contradiction, needs-human, neverUnattended) and maxRounds, and
// returns the next State plus any deduplicated remediation specs.
func Evaluate(prev *State, expectedSHA string, maxRounds int, neverUnattended []string, rawReport []byte, now time.Time) Decision {
	ts := now.UTC().Format(time.RFC3339)
	sha := strings.ToLower(strings.TrimSpace(expectedSHA))
	next := State{
		SchemaVersion: StateSchemaV1,
		HeadSHA:       sha,
		MaxRounds:     maxRounds,
		UpdatedAt:     ts,
	}
	if prev != nil {
		next.RoundsUsed = prev.RoundsUsed
		next.RemediationBeads = slices.Clone(prev.RemediationBeads)
		next.LastReportSummary = prev.LastReportSummary
	}

	if !IsValidSHA(expectedSHA) {
		reason := fmt.Sprintf("invalid acceptance report: expected head_sha %q is not 40-hex", expectedSHA)
		next.Status = StatusEscalated
		next.EscalationReason = reason
		return Decision{Action: ActionEscalate, NextState: next, Reason: reason}
	}

	rep, err := ParseReport(rawReport, "", expectedSHA)
	if err != nil {
		reason := "invalid acceptance report: " + err.Error()
		next.Status = StatusEscalated
		next.EscalationReason = reason
		return Decision{Action: ActionEscalate, NextState: next, Reason: reason}
	}

	next.LastReportSummary = strings.TrimSpace(rep.Summary)

	if rep.Verdict == VerdictPass {
		next.Status = StatusPassed
		next.EscalationReason = ""
		return Decision{
			Action:    ActionPass,
			NextState: next,
			Reason:    next.LastReportSummary,
		}
	}

	guarded := make(map[string]struct{}, len(neverUnattended)+1)
	guarded["needs-human"] = struct{}{}
	for _, tok := range neverUnattended {
		if t := strings.ToLower(strings.TrimSpace(tok)); t != "" {
			guarded[t] = struct{}{}
		}
	}

	var blocking []Gap
	for _, g := range rep.Gaps {
		if g.Severity != SeverityBlocking {
			continue
		}
		cat := strings.ToLower(strings.TrimSpace(g.Category))
		if cat == "spec-contradiction" || cat == "needs-human" {
			reason := fmt.Sprintf("acceptance guardrail hit on gap %s: category %q requires human intervention", g.ID, g.Category)
			next.Status = StatusEscalated
			next.EscalationReason = reason
			return Decision{Action: ActionEscalate, NextState: next, Reason: reason}
		}
		if _, hit := guarded[cat]; hit {
			reason := fmt.Sprintf("acceptance guardrail hit on gap %s: category %q matches never_unattended", g.ID, g.Category)
			next.Status = StatusEscalated
			next.EscalationReason = reason
			return Decision{Action: ActionEscalate, NextState: next, Reason: reason}
		}
		for _, lbl := range g.Labels {
			if _, hit := guarded[strings.ToLower(strings.TrimSpace(lbl))]; hit {
				reason := fmt.Sprintf("acceptance guardrail hit on gap %s: guarded label %q", g.ID, lbl)
				next.Status = StatusEscalated
				next.EscalationReason = reason
				return Decision{Action: ActionEscalate, NextState: next, Reason: reason}
			}
		}
		blocking = append(blocking, g)
	}

	if next.RoundsUsed+1 > maxRounds {
		reason := fmt.Sprintf("remediation round cap exhausted (%d/%d)", next.RoundsUsed, maxRounds)
		next.Status = StatusEscalated
		next.EscalationReason = reason
		return Decision{Action: ActionEscalate, NextState: next, Reason: reason}
	}

	remediations := buildRemediations(rep, sha, blocking)
	next.RoundsUsed++
	next.Status = StatusRemediating
	next.EscalationReason = ""
	return Decision{
		Action:       ActionRemediate,
		NextState:    next,
		Remediations: remediations,
		Reason:       next.LastReportSummary,
	}
}

func buildRemediations(rep Report, sha string, blocking []Gap) []RemediationSpec {
	seen := map[string]struct{}{}
	out := make([]RemediationSpec, 0, len(blocking))

	for _, g := range blocking {
		key := DedupKey(rep.EpicID, sha, g.ID)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, remediationFromGap(rep, key, g))
	}

	if len(out) == 0 {
		for _, c := range rep.Checks {
			if c.Status != CheckFail {
				continue
			}
			gapID := "check-" + sanitizeToken(c.Name)
			key := DedupKey(rep.EpicID, sha, gapID)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			summary := strings.TrimSpace(c.Detail)
			if summary == "" {
				summary = fmt.Sprintf("Acceptance check %q failed on %s.", c.Name, rep.HeadSHA)
			}
			out = append(out, remediationFromGap(rep, key, Gap{
				ID:       gapID,
				Title:    fmt.Sprintf("Fix failing acceptance check: %s", c.Name),
				Severity: SeverityBlocking,
				Category: "verification-failure",
				Owner:    "senior-engineer",
				Summary:  summary,
			}))
		}
	}
	return out
}

func remediationFromGap(rep Report, dedupKey string, g Gap) RemediationSpec {
	owner := strings.TrimSpace(g.Owner)
	if owner == "" {
		owner = "mid-engineer"
	}
	labels := []string{RemediationLabel, "persona:" + owner}
	for _, lbl := range g.Labels {
		lbl = strings.TrimSpace(lbl)
		if lbl != "" && !slices.Contains(labels, lbl) {
			labels = append(labels, lbl)
		}
	}
	var desc strings.Builder
	desc.WriteString(DedupLine(dedupKey))
	desc.WriteString("\n\n")
	desc.WriteString(strings.TrimSpace(g.Summary))
	if len(g.SpecRefs) > 0 {
		desc.WriteString("\n\nSpec refs:\n")
		for _, ref := range g.SpecRefs {
			desc.WriteString("- " + strings.TrimSpace(ref) + "\n")
		}
	}
	if len(g.Files) > 0 {
		desc.WriteString("\nFiles:\n")
		for _, f := range g.Files {
			desc.WriteString("- " + strings.TrimSpace(f) + "\n")
		}
	}
	if len(g.AcceptanceCriteria) > 0 {
		desc.WriteString("\nAcceptance criteria:\n")
		for _, ac := range g.AcceptanceCriteria {
			desc.WriteString("- " + strings.TrimSpace(ac) + "\n")
		}
	}
	return RemediationSpec{
		GapID:       g.ID,
		DedupKey:    dedupKey,
		Title:       fmt.Sprintf("[acceptance] %s", strings.TrimSpace(g.Title)),
		Description: strings.TrimSpace(desc.String()),
		Labels:      labels,
		Priority:    1,
		Owner:       owner,
	}
}

func sanitizeToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonTokenChars.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}
