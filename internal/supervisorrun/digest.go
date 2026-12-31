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
	ID      string
	Queued  bool
	Quiet   bool
	Count   int
	Dropped int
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
	dropped := pruneDigestQueueCap(s)
	return digestEnqueueResult{ID: entry.ID, Queued: true, Count: len(s.DigestQueue), Dropped: dropped}
}

func digestEntryMatchesRecord(x DigestEntry, cand EscalationRecord) bool {
	if x.ID == cand.ID || sameSubject(x.Subject, cand.Subject) {
		return true
	}
	return strings.HasPrefix(x.Cause, "alert:") && x.Cause == cand.Cause &&
		(x.Repo == cand.Repo || x.Repo == "" || cand.Repo == "")
}

func pruneDigestQueueCap(s *RuntimeState) int {
	if len(s.DigestQueue) <= maxDigestEntries {
		return 0
	}
	dropped := len(s.DigestQueue) - maxDigestEntries
	order := make([]int, len(s.DigestQueue))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return s.DigestQueue[order[i]].LastSeenAt.Before(s.DigestQueue[order[j]].LastSeenAt)
	})
	drop := make([]bool, len(s.DigestQueue))
	for _, idx := range order[:dropped] {
		drop[idx] = true
	}
	kept := make([]DigestEntry, 0, maxDigestEntries)
	for i, e := range s.DigestQueue {
		if !drop[i] {
			kept = append(kept, e)
		}
	}
	s.DigestQueue = kept
	s.DigestDropped += dropped
	return dropped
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

// clearDigestCauses removes queued digest entries whose cause cleared and
// returns the removed entries for logging.
func clearDigestCauses(s *RuntimeState, flow string, causes []string) []DigestEntry {
	if len(s.DigestQueue) == 0 || len(causes) == 0 {
		return nil
	}
	var removed []DigestEntry
	kept := make([]DigestEntry, 0, len(s.DigestQueue))
	for _, x := range s.DigestQueue {
		if (x.Flow == flow || x.Flow == "") && slices.ContainsFunc(causes, func(c string) bool {
			return supervisorflows.ClosesOnClear(c, x.Cause, x.Severity)
		}) {
			removed = append(removed, x)
			continue
		}
		kept = append(kept, x)
	}
	if len(kept) == 0 {
		s.DigestQueue = nil
	} else {
		s.DigestQueue = kept
	}
	return removed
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
// Reaching maxDigestEntries triggers an early flush; otherwise the flush waits
// until interval has elapsed since max(LastDigestAt, oldest queued item's
// FirstSeenAt) so a lone item after a quiet period still batches for up to one
// interval.
func digestDue(st RuntimeState, interval time.Duration, now time.Time) bool {
	if len(st.DigestQueue) == 0 || interval <= 0 {
		return false
	}
	if len(st.DigestQueue) >= maxDigestEntries {
		return true
	}
	oldest := st.DigestQueue[0].FirstSeenAt
	for _, e := range st.DigestQueue[1:] {
		if !e.FirstSeenAt.IsZero() && (oldest.IsZero() || e.FirstSeenAt.Before(oldest)) {
			oldest = e.FirstSeenAt
		}
	}
	anchor := st.LastDigestAt
	if anchor.IsZero() || (!oldest.IsZero() && oldest.After(anchor)) {
		anchor = oldest
	}
	if anchor.IsZero() {
		return true
	}
	return now.Sub(anchor) >= interval
}

// flushDigestQueue folds all queued DigestEntry items into a single daily ops
// digest EscalationRecord (sev2 or sev3, never sev1), clears DigestQueue and
// DigestDropped, and stamps LastDigestAt.
func flushDigestQueue(s *RuntimeState, now time.Time) (EscalationRecord, []DigestEntry, int, bool) {
	if len(s.DigestQueue) == 0 {
		return EscalationRecord{}, nil, 0, false
	}
	dropped := s.DigestDropped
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
	baseKey := strings.Join([]string{supervisorflows.DigestFlowName, supervisorflows.DigestWakeSummary, nowUTC.Format(time.RFC3339Nano)}, "|")
	dedupKey := baseKey
	id := EscalationID(dedupKey)
	for n := 2; slices.ContainsFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id }); n++ {
		dedupKey = fmt.Sprintf("%s|%d", baseKey, n)
		id = EscalationID(dedupKey)
	}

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

	summary := formatDigestSummary(dateStr, len(entries), sev2Count, sev3Count, dropped, flows)
	diagnosis := formatDigestDiagnosis(entries, dropped)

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

	s.Escalations = append(s.Escalations, rec)
	s.DigestQueue = nil
	s.DigestDropped = 0
	s.LastDigestAt = nowUTC
	return rec, entries, dropped, true
}

func formatDigestSummary(dateStr string, total, sev2Count, sev3Count, dropped int, flows []string) string {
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
	droppedText := ""
	if dropped > 0 {
		droppedText = fmt.Sprintf("; %d earlier item(s) dropped at queue cap", dropped)
	}
	return fmt.Sprintf("Daily ops digest (%s): %d non-urgent maintenance item(s)%s%s%s", dateStr, total, sevText, flowText, droppedText)
}

func formatDigestDiagnosis(entries []DigestEntry, dropped int) string {
	var b strings.Builder
	if dropped > 0 {
		fmt.Fprintf(&b, "- [cap] %d earlier item(s) dropped when digest queue exceeded %d", dropped, maxDigestEntries)
	}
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

func buildDigestWake(rec EscalationRecord, entries []DigestEntry, dropped int, now time.Time) Wake {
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
	facts := map[string]any{
		"date":       now.UTC().Format("2006-01-02"),
		"item_count": len(entries),
		"items":      items,
	}
	if dropped > 0 {
		facts["dropped_count"] = dropped
	}
	exc := supervisorflows.WakeException{
		Flow:     supervisorflows.DigestFlowName,
		Kind:     supervisorflows.DigestWakeSummary,
		Severity: supervisorflows.WakeEscalate,
		Target:   rec.Target,
		Summary:  rec.Summary,
		Facts:    facts,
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
// elapsed, the queue reaches its cap, or digest batching is disabled with
// queued items remaining.
func (r *Runner) reconcileDigest() {
	policy := r.digestPolicy()
	disabled := !policy.Enabled || policy.Interval <= 0
	now := r.clock.Now().UTC()
	st := r.load()
	if len(st.DigestQueue) == 0 {
		return
	}
	if !disabled && !digestDue(st, policy.Interval, now) {
		return
	}
	var (
		rec     EscalationRecord
		entries []DigestEntry
		dropped int
		flushed bool
	)
	r.update(func(s *RuntimeState) {
		if len(s.DigestQueue) == 0 {
			return
		}
		if !disabled && !digestDue(*s, policy.Interval, now) {
			return
		}
		rec, entries, dropped, flushed = flushDigestQueue(s, now)
	})
	if !flushed {
		return
	}
	if disabled {
		r.cfg.Logf("digest: flushed %d queued maintenance item(s) into %s because digest batching is disabled", len(entries), rec.ID)
	} else {
		r.cfg.Logf("digest: flushed %d maintenance item(s) into daily ops digest %s", len(entries), rec.ID)
	}
	w := buildDigestWake(rec, entries, dropped, now)
	r.enqueueWake(w)
	r.notify(w)
}
