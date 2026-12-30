package supervisorrun

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

const digestRecommendation = "Review batched non-urgent maintenance items in the daily ops digest; resolve when reviewed."

type digestEnqueueResult struct {
	ID     string
	Queued bool
	Quiet  bool
	Count  int
}

// enqueueDigestEntry adds or deduplicates a non-urgent sev2/sev3 maintenance
// wake into RuntimeState.DigestQueue instead of opening an individual
// needs_decision escalation. A wake on an answered subject whose state did not
// worsen stays quiet.
func enqueueDigestEntry(s *RuntimeState, e supervisorflows.WakeException, now time.Time) digestEnqueueResult {
	cand := wakeRecord(e, false, now)
	if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool {
		return x.ID == cand.ID || sameSubject(x.Subject, cand.Subject) || sameAlertCause(x, cand)
	}); i >= 0 {
		r := s.Escalations[i]
		if !r.IsAnswered() {
			// An open unanswered escalation already covers this subject; skip
			// queueing a duplicate digest item.
			return digestEnqueueResult{ID: r.ID, Quiet: true}
		}
		if worse, _ := supervisorflows.Worse(answeredSnapshot(s, r, r.snapshot()), cand.snapshot()); !worse {
			return digestEnqueueResult{ID: r.ID, Quiet: true}
		}
	} else if mem, ok := answerForWake(s, cand); ok {
		if worse, _ := supervisorflows.Worse(mem.Snapshot, cand.snapshot()); !worse {
			return digestEnqueueResult{Quiet: true}
		}
	}

	nowUTC := now.UTC()
	if i := slices.IndexFunc(s.DigestQueue, func(x DigestEntry) bool {
		return digestEntryMatchesRecord(x, cand)
	}); i >= 0 {
		d := &s.DigestQueue[i]
		d.Count++
		d.LastSeenAt = nowUTC
		if cand.Severity.Rank() > d.Severity.Rank() {
			d.Severity = cand.Severity
		}
		if cand.AlertSeverity != "" && supervisorflows.AlertRank(cand.AlertSeverity) >= supervisorflows.AlertRank(d.AlertSeverity) {
			d.AlertSeverity = cand.AlertSeverity
		}
		if cand.Summary != "" {
			d.Summary = cand.Summary
		}
		if d.Cause == "" {
			d.Cause = cand.Cause
		}
		if d.Repo == "" {
			d.Repo = cand.Repo
		}
		if d.BeadID == "" {
			d.BeadID = cand.BeadID
		}
		return digestEnqueueResult{ID: d.ID, Queued: true, Count: len(s.DigestQueue)}
	}

	entry := DigestEntry{
		ID:            cand.ID,
		DedupKey:      cand.DedupKey,
		Subject:       cand.Subject,
		Cause:         cand.Cause,
		Flow:          cand.Flow,
		Kind:          cand.Kind,
		Repo:          cand.Repo,
		Target:        cand.Target,
		Summary:       cand.Summary,
		Severity:      cand.Severity,
		AlertSeverity: cand.AlertSeverity,
		BeadID:        cand.BeadID,
		Count:         1,
		FirstSeenAt:   nowUTC,
		LastSeenAt:    nowUTC,
	}
	s.DigestQueue = append(s.DigestQueue, entry)
	pruneDigestQueueCap(s)
	return digestEnqueueResult{ID: entry.ID, Queued: true, Count: len(s.DigestQueue)}
}

func digestEntryMatchesRecord(x DigestEntry, cand EscalationRecord) bool {
	if x.ID == cand.ID || sameSubject(x.Subject, cand.Subject) {
		return true
	}
	return strings.HasPrefix(x.Cause, "alert:") && x.Cause == cand.Cause &&
		(x.Repo == cand.Repo || x.Repo == "" || cand.Repo == "")
}

func pruneDigestQueueCap(s *RuntimeState) {
	if len(s.DigestQueue) <= maxDigestEntries {
		return
	}
	order := make([]int, len(s.DigestQueue))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return s.DigestQueue[order[i]].LastSeenAt.Before(s.DigestQueue[order[j]].LastSeenAt)
	})
	drop := make([]bool, len(s.DigestQueue))
	for _, idx := range order[:len(s.DigestQueue)-maxDigestEntries] {
		drop[idx] = true
	}
	kept := make([]DigestEntry, 0, maxDigestEntries)
	for i, e := range s.DigestQueue {
		if !drop[i] {
			kept = append(kept, e)
		}
	}
	s.DigestQueue = kept
}

// removeDigestEntryFor drops any queued digest entry matching cand (for
// example when a previously non-urgent maintenance alert worsens to sev1 and
// escalates immediately).
func removeDigestEntryFor(s *RuntimeState, cand EscalationRecord) {
	if len(s.DigestQueue) == 0 {
		return
	}
	s.DigestQueue = slices.DeleteFunc(s.DigestQueue, func(x DigestEntry) bool {
		return digestEntryMatchesRecord(x, cand)
	})
	if len(s.DigestQueue) == 0 {
		s.DigestQueue = nil
	}
}

// clearDigestCauses removes queued digest entries whose cause cleared.
func clearDigestCauses(s *RuntimeState, flow string, causes []string) {
	if len(s.DigestQueue) == 0 || len(causes) == 0 {
		return
	}
	s.DigestQueue = slices.DeleteFunc(s.DigestQueue, func(x DigestEntry) bool {
		if x.Flow != flow && x.Flow != "" {
			return false
		}
		return slices.ContainsFunc(causes, func(c string) bool {
			return supervisorflows.ClosesOnClear(c, x.Cause, x.Severity)
		})
	})
	if len(s.DigestQueue) == 0 {
		s.DigestQueue = nil
	}
}

// resolveDecidedDigestEntries removes queued digest entries settled by an
// operator approval decision.
func resolveDecidedDigestEntries(s *RuntimeState, approvalID, repo, targetRef, bead string) {
	if len(s.DigestQueue) == 0 {
		return
	}
	norm := func(t string) string { return strings.TrimPrefix(strings.TrimSpace(t), "#") }
	targetRef = norm(targetRef)
	s.DigestQueue = slices.DeleteFunc(s.DigestQueue, func(x DigestEntry) bool {
		sameRepo := x.Repo == "" || repo == "" || x.Repo == repo
		return (approvalID != "" && (x.Target == approvalID || x.Cause == "approval:"+approvalID)) ||
			(targetRef != "" && sameRepo && x.Flow != supervisorflows.ReleaseRunFlowName && norm(x.Target) == targetRef) ||
			(bead != "" && sameRepo && x.BeadID == bead)
	})
	if len(s.DigestQueue) == 0 {
		s.DigestQueue = nil
	}
}

// digestDue reports whether RuntimeState.DigestQueue should flush at now.
func digestDue(st RuntimeState, interval time.Duration, now time.Time) bool {
	if len(st.DigestQueue) == 0 || interval <= 0 {
		return false
	}
	if !st.LastDigestAt.IsZero() {
		return now.Sub(st.LastDigestAt) >= interval
	}
	oldest := st.DigestQueue[0].FirstSeenAt
	for _, e := range st.DigestQueue[1:] {
		if !e.FirstSeenAt.IsZero() && (oldest.IsZero() || e.FirstSeenAt.Before(oldest)) {
			oldest = e.FirstSeenAt
		}
	}
	if oldest.IsZero() {
		return true
	}
	return now.Sub(oldest) >= interval
}

// flushDigestQueue folds all queued DigestEntry items into a single daily ops
// digest EscalationRecord (sev2 or sev3, never sev1), clears DigestQueue, and
// stamps LastDigestAt.
func flushDigestQueue(s *RuntimeState, now time.Time) (EscalationRecord, []DigestEntry, bool) {
	if len(s.DigestQueue) == 0 {
		return EscalationRecord{}, nil, false
	}
	entries := slices.Clone(s.DigestQueue)
	slices.SortFunc(entries, func(a, b DigestEntry) int {
		if c := cmp.Compare(b.Severity.Rank(), a.Severity.Rank()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Flow, b.Flow); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Target, b.Target); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	nowUTC := now.UTC()
	dateStr := nowUTC.Format("2006-01-02")
	stamp := nowUTC.Format(time.RFC3339)
	dedupKey := strings.Join([]string{supervisorflows.DigestFlowName, supervisorflows.DigestWakeSummary, nowUTC.Format(time.RFC3339Nano)}, "|")
	id := EscalationID(dedupKey)

	var sev2Count, sev3Count int
	flows := make([]string, 0, len(entries))
	maxSev := supervisorflows.Sev3
	for _, e := range entries {
		if e.Severity == supervisorflows.Sev2 {
			sev2Count++
			maxSev = supervisorflows.Sev2
		} else {
			sev3Count++
		}
		if e.Flow != "" && !slices.Contains(flows, e.Flow) {
			flows = append(flows, e.Flow)
		}
	}
	slices.Sort(flows)

	summary := formatDigestSummary(dateStr, len(entries), sev2Count, sev3Count, flows)
	diagnosis := formatDigestDiagnosis(entries)

	rec := EscalationRecord{
		ID:             id,
		DedupKey:       dedupKey,
		Flow:           supervisorflows.DigestFlowName,
		Kind:           supervisorflows.DigestWakeSummary,
		Target:         stamp,
		Summary:        scrubEscalationText(summary, maxEscalationSummaryBytes),
		Diagnosis:      scrubEscalationText(diagnosis, maxEscalationDiagnosisBytes),
		Recommendation: digestRecommendation,
		Disposition:    EscalationDispositionNeedsDecision,
		Severity:       maxSev,
		Subject:        scrubEscalationText(supervisorflows.Subject(supervisorflows.DigestFlowName, supervisorflows.DigestWakeSummary, "", stamp, nil), maxEscalationFieldBytes),
		CreatedAt:      nowUTC,
		UpdatedAt:      nowUTC,
	}

	if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id }); i >= 0 {
		existing := &s.Escalations[i]
		existing.Summary = rec.Summary
		existing.Diagnosis = rec.Diagnosis
		existing.Recommendation = rec.Recommendation
		if rec.Severity.Rank() > existing.Severity.Rank() {
			existing.Severity = rec.Severity
		}
		existing.Disposition = EscalationDispositionNeedsDecision
		existing.Answer = ""
		existing.AnsweredBy = ""
		existing.AnsweredAt = time.Time{}
		existing.UpdatedAt = nowUTC
		rec = *existing
	} else {
		s.Escalations = append(s.Escalations, rec)
	}
	s.DigestQueue = nil
	s.LastDigestAt = nowUTC
	return rec, entries, true
}

func formatDigestSummary(dateStr string, total, sev2Count, sev3Count int, flows []string) string {
	var sevParts []string
	if sev2Count > 0 {
		sevParts = append(sevParts, fmt.Sprintf("%d sev2", sev2Count))
	}
	if sev3Count > 0 {
		sevParts = append(sevParts, fmt.Sprintf("%d sev3", sev3Count))
	}
	sevText := ""
	if len(sevParts) > 0 {
		sevText = " (" + strings.Join(sevParts, ", ") + ")"
	}
	flowText := ""
	if len(flows) > 0 {
		flowText = " across " + strings.Join(flows, ", ")
	}
	return fmt.Sprintf("Daily ops digest (%s): %d non-urgent maintenance item(s)%s%s", dateStr, total, sevText, flowText)
}

func formatDigestDiagnosis(entries []DigestEntry) string {
	var b strings.Builder
	for i, e := range entries {
		sev := string(e.Severity)
		if sev == "" {
			sev = string(supervisorflows.Sev2)
		}
		var head strings.Builder
		fmt.Fprintf(&head, "- [%s] ", sev)
		if e.Flow != "" {
			head.WriteString(e.Flow)
			head.WriteByte('/')
		}
		head.WriteString(e.Kind)
		if e.Repo != "" {
			head.WriteByte(' ')
			head.WriteString(e.Repo)
		}
		if e.Target != "" {
			head.WriteByte(' ')
			head.WriteString(e.Target)
		}
		if e.Count > 1 {
			fmt.Fprintf(&head, " (x%d)", e.Count)
		}
		if e.Summary != "" {
			head.WriteString(": ")
			head.WriteString(e.Summary)
		}
		line := head.String()
		if b.Len() > 0 {
			line = "\n" + line
		}
		remaining := len(entries) - i
		reserve := 0
		if remaining > 1 {
			reserve = 24
		}
		if b.Len()+len(line)+reserve > maxEscalationDiagnosisBytes {
			fmt.Fprintf(&b, "\n- +%d more item(s)", remaining)
			break
		}
		b.WriteString(line)
	}
	return b.String()
}

func buildDigestWake(rec EscalationRecord, entries []DigestEntry, now time.Time) Wake {
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		items = append(items, map[string]any{
			"flow":     e.Flow,
			"kind":     e.Kind,
			"repo":     e.Repo,
			"target":   e.Target,
			"severity": string(e.Severity),
			"count":    max(e.Count, 1),
			"summary":  e.Summary,
		})
	}
	exc := supervisorflows.WakeException{
		Flow:     supervisorflows.DigestFlowName,
		Kind:     supervisorflows.DigestWakeSummary,
		Severity: supervisorflows.WakeEscalate,
		Target:   rec.Target,
		Summary:  rec.Summary,
		Facts: map[string]any{
			"date":       now.UTC().Format("2006-01-02"),
			"item_count": len(entries),
			"items":      items,
		},
		DedupKey: rec.DedupKey,
	}
	return Wake{
		Source:   "flow:" + supervisorflows.DigestFlowName,
		Summary:  fmt.Sprintf("%s (%d items) [escalation %s]", supervisorflows.DigestWakeSummary, len(entries), rec.ID),
		Detail:   exc.Prompt(),
		flow:     supervisorflows.DigestFlowName,
		kind:     supervisorflows.DigestWakeSummary,
		dedupKey: rec.DedupKey,
	}
}

func (r *Runner) digestPolicy() supervisorflows.DigestPolicy {
	return supervisorflows.DigestPolicyFromConfig(r.cfg.Runtime.Digest)
}

// reconcileDigest flushes RuntimeState.DigestQueue into a single daily ops
// digest summary escalation and wake once the configured digest interval has
// elapsed.
func (r *Runner) reconcileDigest() {
	policy := r.digestPolicy()
	if !policy.Enabled || policy.Interval <= 0 {
		return
	}
	now := r.clock.Now().UTC()
	if !digestDue(r.load(), policy.Interval, now) {
		return
	}
	var (
		rec     EscalationRecord
		entries []DigestEntry
		flushed bool
	)
	r.update(func(s *RuntimeState) {
		if !digestDue(*s, policy.Interval, now) {
			return
		}
		rec, entries, flushed = flushDigestQueue(s, now)
	})
	if !flushed {
		return
	}
	r.cfg.Logf("digest: flushed %d maintenance item(s) into daily ops digest %s", len(entries), rec.ID)
	w := buildDigestWake(rec, entries, now)
	r.enqueueWake(w)
	r.notify(w)
}
