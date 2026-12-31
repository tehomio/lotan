package supervisorflows

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Severity says how urgently an escalation needs a person. Only Sev1
// goes to the operator; the rest is the supervisor's work, listed in a digest.
type Severity string

// The severities.
const (
	// Sev1: production is down or about to be, data or redundancy is at risk,
	// a security exposure is active, or a release or deploy is stuck and
	// blocks everything else.
	Sev1 Severity = "sev1"
	// Sev2: real but not urgent; the supervisor works it and digests it.
	Sev2 Severity = "sev2"
	// Sev3: FYI.
	Sev3 Severity = "sev3"
)

// Rank orders severities by urgency: sev1 3, sev2 2, sev3 1, unknown 0.
func (s Severity) Rank() int {
	switch s {
	case Sev1:
		return 3
	case Sev2:
		return 2
	case Sev3:
		return 1
	}
	return 0
}

// Standard fact keys a flow sets on a WakeException so Classify, Subject and
// Cause can derive severity, subject and cause from facts instead of from the
// flow's name.
const (
	// FactAtRisk is what is at risk: a []string of the AtRisk* classes.
	FactAtRisk = "at_risk"
	// FactBlocking is a bool: the condition blocks everything else (a stuck
	// release or deploy).
	FactBlocking = "blocking"
	// FactStorageFault is a bool: the alert was classified as a storage or
	// backup fault, persisted so reclassification keeps sev1 with data and
	// redundancy at risk.
	FactStorageFault = "storage_fault"
	// FactAlertSeverity is the alert provider's severity word.
	FactAlertSeverity = "alert_severity"
	// FactAlertState is the alert's state: firing, resolved, ok, ...
	FactAlertState = "alert_state"
	// FactConditionRank is a number; higher is worse (for example the count of
	// failing disks). Worse compares it.
	FactConditionRank = "condition_rank"
	// FactImpact is one sentence saying what is at risk.
	FactImpact = "impact"
	// FactCause is an explicit Cause, which wins over the derived one.
	FactCause = "cause"
	// FactAlertKey and FactSource name an alert: its key and the alert source
	// (the flow's configured source name). Together they give the alert cause.
	FactAlertKey = "alert_key"
	FactSource   = "source"
	// FactPR is the pull request number the wake concerns (number or "#N").
	FactPR = "pr"
	// FactBead is the bead the wake concerns; FactEpic is the fallback.
	FactBead = "bead"
	FactEpic = "epic"
	// FactApproval is the approval card id the wake concerns.
	FactApproval = "approval"
	// FactWorkflow is the CI workflow name the wake concerns.
	FactWorkflow = "workflow"
	// FactSuggestedAction is the suggested operator action carried on a wake
	// (for example OwnerDecisionAction).
	FactSuggestedAction = "suggested_action"
	// FactRecommendation is one-sentence operator guidance carried on a wake.
	FactRecommendation = "recommendation"
)

// What can be at risk (FactAtRisk values).
const (
	AtRiskProduction = "production"
	AtRiskData       = "data"
	AtRiskRedundancy = "redundancy"
	AtRiskSecurity   = "security"
	AtRiskRelease    = "release"
)

// ReleaseRunFlowName is the flow of the hub's release controller wakes
// (internal/hubsupervisor). A release run escalation names the run (or a
// planned pull request) as its target, which is also the target ref of the
// run's own approval cards: deciding such a card never settles it.
const ReleaseRunFlowName = "release-run"

// sev1Classes are the at-risk classes that alone make an escalation sev1.
var sev1Classes = []string{AtRiskProduction, AtRiskData, AtRiskRedundancy, AtRiskSecurity}

// sev1AlertSeverities are the alert severity words that mean "page someone".
var sev1AlertSeverities = []string{"critical", "emergency", "alert", "fatal", "disaster", "page", "p1", "sev1"}

// resolvedAlertStates are the alert states that mean the alert is over.
var resolvedAlertStates = []string{"resolved", "ok", "inactive"}

// storageFaultRE and storageCapacityRE tell a pool or disk integrity fault
// from a capacity warning, which risks neither redundancy nor data. Named
// storage/backup alert families (ProxmoxSmart*, TruenasPoolUnhealthy /
// TrueNASPoolUnhealthy, TruenasScrubErrors / TrueNASScrubErrors,
// TruenasCriticalAlerts / TrueNASCriticalAlerts, PbsBackupStale,
// PbsVerifyFailed) and any alert naming storage or backups (storageThingRE)
// together with a fault (storageWrongRE) are always sev1 regardless of
// severity word or accompanying capacity text. Else a paging alert is a fault
// on any storageFaultRE word unless it speaks of capacity. Alert names such as
// ProxmoxSMARTSelfTestFailed, TrueNASCriticalAlerts or pbs_backup_stale are
// split into words first.
var (
	namedStorageAlertRE = regexp.MustCompile(`(?i)\b(proxmox\s+smart|true\s*nas\s+(?:pool\s+unhealthy|scrub\s+errors?|critical\s+alerts?)|pbs\s+(?:backup\s+stale|verify\s+failed))\b`)
	storageFaultRE      = regexp.MustCompile(`(?i)\b(pools?|zpool|vdevs?|disks?|drives?|scsi\d*|sata|nvme|smart|raid\w*|degraded|resilver\w*|faulted|unavail\w*|checksum)\b`)
	storageThingRE      = regexp.MustCompile(`(?i)\b(pools?|zpool|vdevs?|disks?|drives?|scsi\d*|sata|nvme|smart|raid\w*|sectors?|scrub\w*|resilver\w*|backups?|pbs)\b`)
	storageWrongRE      = regexp.MustCompile(`(?i)\b(errors?|fail\w*|degraded|faulted|unavail\w*|offline|removed|checksum|corrupt\w*|reallocated|uncorrectable|stale|missing|overdue|unhealthy|too\s+old|(?:did\s+)?not\s+run|didn'?t\s+run|missed)\b`)
	storageCapacityRE   = regexp.MustCompile(`(?i)\b(space|usage|capacity|inodes?|quota)\b|\d\s*%`)
	camelBoundaryRE     = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	acronymBoundaryRE   = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
)

// IsStorageBackupFault reports whether texts describe a SMART/disk/ZFS/PBS
// storage or backup fault that puts redundancy or data at risk (sev1)
// regardless of the alert's label severity word. When pages is true (a
// paging severity word), any non-capacity storage fault word also matches.
func IsStorageBackupFault(pages bool, texts ...string) bool {
	text := strings.ReplaceAll(strings.Join(texts, "\n"), "_", " ")
	text = acronymBoundaryRE.ReplaceAllString(camelBoundaryRE.ReplaceAllString(text, "$1 $2"), "$1 $2")
	if namedStorageAlertRE.MatchString(text) {
		return true
	}
	if storageThingRE.MatchString(text) && storageWrongRE.MatchString(text) {
		return true
	}
	return pages && !storageCapacityRE.MatchString(text) && storageFaultRE.MatchString(text)
}

// HasRedundancyOrDataAtRisk reports whether any at_risk entry contains the
// whole word "redundancy" or "data" (splitting on non-letters, case-insensitive).
// Compound values such as "redundancy/data", "data,redundancy", or "data_loss"
// match, while unrelated words such as "metadata" or "database" do not.
func HasRedundancyOrDataAtRisk(atRisk []string) bool {
	for _, s := range atRisk {
		for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return r < 'a' || r > 'z'
		}) {
			if tok == AtRiskRedundancy || tok == AtRiskData {
				return true
			}
		}
	}
	return false
}

// alertCauseKey returns the alert key portion of an "alert:<source>|<key>"
// cause, stripping the source name so a source named "backup" or "pbs" never
// leaks into storage-fault classification.
func alertCauseKey(cause string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(cause), "alert:")
	if !ok {
		return ""
	}
	_, key, ok := strings.Cut(rest, "|")
	if !ok {
		return ""
	}
	return strings.TrimSpace(key)
}

// isAlertWake reports whether a wake represents an alert (rather than a chore,
// deploy, worker question, or alert-source health/poll wake). Storage/backup
// sev1 promotion applies only to alert wakes.
func isAlertWake(flow, kind string, facts map[string]any) bool {
	normKind := normWord(kind)
	if normKind == AlertsWakeSourceDown || normKind == AlertsWakeMCPPoll {
		return false
	}
	if normWord(flow) == AlertsFlowName || normKind == AlertsWakeNewAlert || normKind == AlertsWakeRecurringNoise {
		return true
	}
	if len(facts) == 0 {
		return false
	}
	return factString(facts, FactAlertKey) != "" ||
		factString(facts, FactAlertSeverity) != "" ||
		factString(facts, FactAlertState) != "" ||
		strings.HasPrefix(factString(facts, FactCause), "alert:")
}

// IsStorageBackupFaultWake reports whether the flow, kind and facts represent
// an alert wake classified as a storage or backup fault (including an alert
// record that has already persisted FactStorageFault).
func IsStorageBackupFaultWake(flow, kind string, facts map[string]any) bool {
	if !isAlertWake(flow, kind, facts) || strings.HasPrefix(kind, "renovate-") || kind == WakeApprovalDecided {
		return false
	}
	if sf, _ := facts[FactStorageFault].(bool); sf {
		return true
	}
	alertSev := normWord(factString(facts, FactAlertSeverity))
	return isStorageBackupFaultFacts(facts, slices.Contains(sev1AlertSeverities, alertSev))
}

func isStorageBackupFaultFacts(facts map[string]any, pages bool) bool {
	if len(facts) == 0 {
		return false
	}
	if IsStorageBackupFault(pages, factString(facts, "title"), factString(facts, "body")) {
		return true
	}
	for _, id := range []string{
		factString(facts, "alertname"),
		factString(facts, "alert_name"),
		factString(facts, FactAlertKey),
		alertCauseKey(factString(facts, FactCause)),
	} {
		if id != "" && IsStorageBackupFault(pages, id) {
			return true
		}
	}
	return false
}

// Classify derives an escalation's severity from its facts, not from the flow
// alone, and returns what is at risk and the impact sentence (FactImpact).
// Rules, first match wins:
//
//  1. alert state resolved, ok or inactive: sev3;
//  2. alert wake naming a storage or backup fault: sev1 with data and
//     redundancy unioned into at risk;
//  3. at risk includes production, data, redundancy or security: sev1;
//  4. at risk includes release and the condition is blocking: sev1;
//  5. alert severity critical, emergency, alert, fatal, disaster, page, p1 or
//     sev1 (any other state): sev1, and at risk defaults to production;
//  6. kind renovate-*, approval-decided or alert-recurring-noise: sev3;
//  7. otherwise sev2, including every WakeApproval.
//
// The flow name alone never gives sev1; flow and kind are used to distinguish
// alert wakes from non-alert wakes (chores, deploys, questions) for rule 2.
// The returned AtRisk is normalized (lower-case, sorted, no repeats) and never
// nil-versus-empty significant.
func Classify(flow, kind string, wake WakeSeverity, facts map[string]any) (sev Severity, atRisk []string, impact string) {
	atRisk = factStrings(facts[FactAtRisk])
	impact = strings.TrimSpace(factString(facts, FactImpact))
	state := normWord(factString(facts, FactAlertState))
	alertSev := normWord(factString(facts, FactAlertSeverity))
	blocking, _ := facts[FactBlocking].(bool)

	switch {
	case slices.Contains(resolvedAlertStates, state):
		return Sev3, atRisk, impact
	case IsStorageBackupFaultWake(flow, kind, facts):
		atRisk = factStrings(append(slices.Clone(atRisk), AtRiskData, AtRiskRedundancy))
		return Sev1, atRisk, impact
	case hasAny(atRisk, sev1Classes) || HasRedundancyOrDataAtRisk(atRisk):
		return Sev1, atRisk, impact
	case slices.Contains(atRisk, AtRiskRelease) && blocking:
		return Sev1, atRisk, impact
	case slices.Contains(sev1AlertSeverities, alertSev):
		if len(atRisk) == 0 {
			atRisk = []string{AtRiskProduction}
		}
		return Sev1, atRisk, impact
	case strings.HasPrefix(kind, "renovate-"), kind == WakeApprovalDecided, kind == AlertsWakeRecurringNoise:
		return Sev3, atRisk, impact
	}
	_ = wake // WakeApproval and every other wake severity land on sev2.
	return Sev2, atRisk, impact
}

// OwnerDecisionAction is the suggested action for an escalation that requires
// a decision only the owner can take (cost approval, waiver, admin-only, or
// human gate).
const OwnerDecisionAction = "owner-decision"

// IsOwnerDecisionKind reports whether an escalation represents a decision only
// the owner can take, so it surfaces as needs-you regardless of alert severity
// while severity stays strictly for alerts.
func IsOwnerDecisionKind(flow, kind, suggestedAction string) bool {
	flow = normWord(flow)
	kind = normWord(kind)
	suggestedAction = normWord(suggestedAction)
	if suggestedAction == OwnerDecisionAction {
		return true
	}
	if flow == "question" && kind == "worker-question" {
		return true
	}
	switch kind {
	case WakeParkedNeedsHuman, WakeBlockerHeld, OwnerDecisionAction:
		return true
	}
	return false
}

// Subject names what an escalation is about, so one subject appears once
// however many wakes, kinds or head SHAs concern it. A worker question
// (flow "question", kind "worker-question") keys on "<repo>|question|<target>"
// and any other owner-decision escalation (IsOwnerDecisionKind) keys on
// "<repo>|owner-decision|<kind>|<id>" so it stays one card across target/bead
// shapes, never merges into an unrelated bead or epic escalation, keeps its
// own text, and is not silenced by an answer to a different escalation about
// the same bead. For parked-needs-human, <id> prefers FactBead before target,
// then FactEpic; for blocker-held, <id> prefers target (or the "blocker" fact)
// before FactBead/FactEpic so distinct held blockers on the same bead stay
// separate; for other owner-decision kinds, <id> prefers target unless it names
// a run, in which case FactBead wins.
// Otherwise, in order: the pull request ("<repo>|pr|#N"; "#N", "N" and FactPR
// all name the same PR), the bead ("<repo>|bead|<id>", from FactBead or
// FactEpic), the alert ("<repo>|alert|<key>", from FactAlertKey), else
// "<repo>|<flow>|<kind>|<target>". The repo always separates subjects.
func Subject(flow, kind, repo, target string, facts map[string]any) string {
	repo = strings.TrimSpace(repo)
	if normWord(flow) == "question" && normWord(kind) == "worker-question" {
		return repo + "|question|" + strings.TrimSpace(target)
	}
	if IsOwnerDecisionKind(flow, kind, factString(facts, FactSuggestedAction)) {
		normKind := normWord(kind)
		target = strings.TrimSpace(target)
		var id string
		switch normKind {
		case WakeParkedNeedsHuman:
			id = firstNonEmpty(factString(facts, FactBead), target, factString(facts, FactEpic))
		case WakeBlockerHeld:
			id = firstNonEmpty(target, factString(facts, "blocker"), factString(facts, FactBead), factString(facts, FactEpic))
		default:
			if target != "" && !isRunTarget(target, facts) {
				id = target
			} else {
				id = firstNonEmpty(factString(facts, FactBead), target, factString(facts, FactEpic))
			}
		}
		return strings.Join([]string{repo, "owner-decision", normKind, id}, "|")
	}
	switch {
	case prRef(target, facts) != "":
		return repo + "|pr|" + prRef(target, facts)
	case factString(facts, FactBead) != "":
		return repo + "|bead|" + factString(facts, FactBead)
	case factString(facts, FactEpic) != "":
		return repo + "|bead|" + factString(facts, FactEpic)
	case factString(facts, FactAlertKey) != "":
		return repo + "|alert|" + factString(facts, FactAlertKey)
	}
	return strings.Join([]string{repo, flow, kind, strings.TrimSpace(target)}, "|")
}

// Cause names the condition whose disappearance closes an escalation: an
// explicit FactCause, else "alert:<source>|<key>", "workflow:<name>",
// "approval:<id>", "pr:#N" or "bead:<id>" from the facts in that order, else
// "" (no cause: only a person or the supervisor closes it). A cause carries no
// repository; the consumer matches it against escalations of the same repo.
func Cause(flow, kind, repo, target string, facts map[string]any) string {
	_, _, _ = flow, kind, repo
	switch {
	case factString(facts, FactCause) != "":
		return factString(facts, FactCause)
	case factString(facts, FactAlertKey) != "":
		return "alert:" + factString(facts, FactSource) + "|" + factString(facts, FactAlertKey)
	case factString(facts, FactWorkflow) != "":
		return "workflow:" + factString(facts, FactWorkflow)
	case factString(facts, FactApproval) != "":
		return "approval:" + factString(facts, FactApproval)
	case prRef(target, facts) != "":
		return "pr:" + prRef(target, facts)
	case factString(facts, FactBead) != "":
		return "bead:" + factString(facts, FactBead)
	case factString(facts, FactEpic) != "":
		return "bead:" + factString(facts, FactEpic)
	}
	return ""
}

// quietClearPrefix marks a cleared cause (FlowReport.Cleared) that is gone
// only because its alert went quiet, not because it was resolved.
const quietClearPrefix = "quiet:"

// QuietCleared is the cleared-cause entry for cause when it is gone only
// because its alert went quiet past the quiet window. A consumer closes the
// non-sev1 escalations with that cause and keeps a sev1 open: silence is not
// a fix.
func QuietCleared(cause string) string { return quietClearPrefix + cause }

// ParseCleared splits a cleared-cause entry into its cause and whether it is a
// quiet clear (QuietCleared).
func ParseCleared(entry string) (cause string, quiet bool) {
	if c, ok := strings.CutPrefix(entry, quietClearPrefix); ok {
		return c, true
	}
	return entry, false
}

// ClosesOnClear reports whether a cleared-cause entry closes an open
// escalation with cause and severity sev: the causes must match, and a quiet
// clear never closes a sev1 (an empty or unknown severity counts as sev1).
func ClosesOnClear(entry, cause string, sev Severity) bool {
	c, quiet := ParseCleared(entry)
	if cause == "" || c != cause {
		return false
	}
	return !quiet || (sev != Sev1 && sev.Rank() != 0)
}

// Snapshot is the state of an escalation's subject when the operator answered
// it, kept to tell later whether the state got worse. It is stored in
// runtime-state.json.
type Snapshot struct {
	Severity Severity `json:"severity,omitempty"`
	// AtRisk is the normalized at-risk set.
	AtRisk []string `json:"at_risk,omitempty"`
	// AlertSeverity is the normalized alert severity word, compared by rank.
	AlertSeverity string `json:"alert_severity,omitempty"`
	// ConditionRank is FactConditionRank; higher is worse.
	ConditionRank int `json:"condition_rank,omitempty"`
	// Blocking is FactBlocking; a state reopened from this snapshot keeps
	// blocking so it keeps the severity blocking gave it.
	Blocking bool `json:"blocking,omitempty"`
}

// NewSnapshot builds the Snapshot of an escalation with the given severity and
// at-risk set, reading alert severity and condition rank from facts.
func NewSnapshot(sev Severity, atRisk []string, facts map[string]any) Snapshot {
	s := Snapshot{
		Severity:      sev,
		AtRisk:        factStrings(atRisk),
		AlertSeverity: normWord(factString(facts, FactAlertSeverity)),
	}
	if n, ok := factNumber(facts[FactConditionRank]); ok {
		s.ConditionRank = n
	}
	s.Blocking, _ = facts[FactBlocking].(bool)
	return s
}

// AlertRank orders alert severity words, higher is worse; unknown and empty
// rank 0.
func AlertRank(word string) int { return alertRank(word) }

// alertRank orders alert severity words; unknown and empty rank 0.
func alertRank(word string) int {
	switch normWord(word) {
	case "info", "informational", "notice", "low", "p4":
		return 1
	case "warning", "warn", "minor", "medium", "p3", "sev3":
		return 2
	case "major", "high", "error", "p2", "sev2":
		return 3
	case "critical", "emergency", "alert", "fatal", "disaster", "page", "p1", "sev1":
		return 4
	}
	return 0
}

// Worse reports whether next is worse than prev in any of four ways, and says
// what changed in a stable, deterministic text. The ways, in this order of
// the text: severity rank up ("severity sev2->sev1"), a new at-risk class
// ("at risk +data +security"), alert severity rank up ("alert severity
// warning->critical"), condition rank up ("condition 1->2"). The parts join
// with "; ". It returns false and "" when nothing got worse.
func Worse(prev, next Snapshot) (worse bool, whatChanged string) {
	var parts []string
	if next.Severity.Rank() > prev.Severity.Rank() {
		parts = append(parts, fmt.Sprintf("severity %s->%s", orNone(string(prev.Severity)), next.Severity))
	}
	var added []string
	for _, c := range factStrings(next.AtRisk) {
		if !slices.Contains(factStrings(prev.AtRisk), c) {
			added = append(added, "+"+c)
		}
	}
	if len(added) > 0 {
		parts = append(parts, "at risk "+strings.Join(added, " "))
	}
	if alertRank(next.AlertSeverity) > alertRank(prev.AlertSeverity) {
		parts = append(parts, fmt.Sprintf("alert severity %s->%s", orNone(prev.AlertSeverity), next.AlertSeverity))
	}
	if next.ConditionRank > prev.ConditionRank {
		parts = append(parts, fmt.Sprintf("condition %d->%d", prev.ConditionRank, next.ConditionRank))
	}
	return len(parts) > 0, strings.Join(parts, "; ")
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// normWord lower-cases and trims an enum-like word.
func normWord(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func isRunTarget(target string, facts map[string]any) bool {
	if target == "" {
		return false
	}
	if run := factString(facts, "run"); run != "" && run == target {
		return true
	}
	return strings.HasPrefix(normWord(target), "run-")
}

func hasAny(have, want []string) bool {
	return slices.ContainsFunc(have, func(s string) bool { return slices.Contains(want, s) })
}

// factString reads a string fact; a number is rendered, anything else is "".
func factString(facts map[string]any, key string) string {
	switch v := facts[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64, int, int64:
		n, _ := factNumber(v)
		return strconv.Itoa(n)
	}
	return ""
}

// factNumber reads a whole number from a JSON or Go number.
func factNumber(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}

// factStrings reads a string list from a []string, a JSON []any or a single
// string, and returns it normalized: lower-case, trimmed, sorted, no repeats,
// nil when empty.
func factStrings(v any) []string {
	var raw []string
	switch x := v.(type) {
	case []string:
		raw = x
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				raw = append(raw, s)
			}
		}
	case string:
		raw = []string{x}
	}
	var out []string
	for _, s := range raw {
		if s = normWord(s); s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// maxPRDigits bounds a pull request number; a security finding's fingerprint is
// 16 hex digits, which can all be decimal.
const maxPRDigits = 9

// prRef returns "#N" when the target or FactPR names a pull request, else "".
// "#3604", "3604" and 3604 all give "#3604". A leading "#" or bare digits is
// a PR; any other target is not, and neither is an alert's target (its key) nor
// a number too long for a PR (an all-digit security fingerprint).
func prRef(target string, facts map[string]any) string {
	cands := []string{factString(facts, FactPR)}
	if factString(facts, FactAlertKey) == "" { // an alert's target is its key, which may be numeric
		cands = append([]string{strings.TrimSpace(target)}, cands...)
	}
	for _, s := range cands {
		d := strings.TrimPrefix(s, "#")
		if n, err := strconv.Atoi(d); err == nil && n > 0 && len(d) <= maxPRDigits && d == strconv.Itoa(n) {
			return "#" + d
		}
	}
	return ""
}
