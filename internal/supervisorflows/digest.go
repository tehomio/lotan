package supervisorflows

import (
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
)

// Flow and wake kind for the batched daily ops digest summary.
const (
	// DigestFlowName is the flow name of emitted daily ops digest summaries.
	DigestFlowName = "digest"
	// DigestWakeSummary is the escalation and wake kind of the single daily
	// ops digest summary emitted when queued maintenance items flush.
	DigestWakeSummary = "daily-ops-digest"
)

// DigestPolicy decides whether a wake exception is a non-urgent sev2/sev3
// maintenance alert that should be routed into the batched daily ops digest
// instead of opening an individual needs_decision interruption.
//
// Immediate escalations are never batched regardless of configuration:
//   - sev1 escalations (as derived by Classify)
//   - active worker questions (flow "question") and owner-only decisions
//     (IsOwnerDecisionKind)
//   - destructive or production approvals and destructive changes
//   - digest summaries themselves and control/resolution wakes
type DigestPolicy struct {
	Enabled       bool
	Interval      time.Duration
	Flows         []string
	Kinds         []string
	AlertPatterns []string
}

// DigestPolicyFromConfig builds a DigestPolicy from [supervisor.runtime.digest].
func DigestPolicyFromConfig(cfg config.SupervisorDigest) DigestPolicy {
	interval := time.Duration(cfg.IntervalMinutes) * time.Minute
	if cfg.Enabled && interval <= 0 {
		interval = time.Duration(config.DefaultDigestIntervalMinutes) * time.Minute
	}
	return DigestPolicy{
		Enabled:       cfg.Enabled,
		Interval:      interval,
		Flows:         []string(cfg.Flows),
		Kinds:         []string(cfg.Kinds),
		AlertPatterns: []string(cfg.AlertPatterns),
	}
}

// immediateApprovalFlows are flows whose WakeApproval wakes represent
// production, release, or security gates and are never routed into the digest.
var immediateApprovalFlows = []string{
	DeployFlowName,
	SecurityFlowName,
	SelfReleaseFlowName,
	ReleaseRunFlowName,
	CloseoutFlowName,
}

// ShouldBatch reports whether e should be routed into the batched daily ops
// digest instead of opening an individual needs_decision interruption.
func (p DigestPolicy) ShouldBatch(e WakeException) bool {
	if !p.Enabled {
		return false
	}
	flow := normWord(e.Flow)
	kind := normWord(e.Kind)
	switch {
	case flow == DigestFlowName, kind == DigestWakeSummary:
		return false
	case kind == WakeApprovalDecided, kind == AlertsWakeMCPPoll, kind == AlertsWakeResolvedRecheck:
		return false
	case flow == "question":
		return false
	case IsOwnerDecisionKind(e.Flow, e.Kind, factString(e.Facts, FactSuggestedAction)):
		return false
	}
	sev, atRisk, _ := Classify(e.Flow, e.Kind, e.Severity, e.Facts)
	if sev == Sev1 || sev.Rank() == 0 {
		return false
	}
	if isDestructiveOrProd(e, flow, kind, atRisk) {
		return false
	}
	if e.Severity == WakeApproval {
		// Fail safe: approvals only batch when explicitly matched by a
		// configured non-destructive kind (such as "renovate-*").
		return p.matchesKind(kind)
	}
	return p.matchesFlow(flow) || p.matchesKind(kind) || p.matchesAlertPattern(e)
}

func (p DigestPolicy) matchesFlow(flow string) bool {
	if flow == "" {
		return false
	}
	for _, f := range p.Flows {
		if normWord(f) == flow {
			return true
		}
	}
	return false
}

func (p DigestPolicy) matchesKind(kind string) bool {
	if kind == "" {
		return false
	}
	for _, raw := range p.Kinds {
		pat := normWord(raw)
		if pat == "" {
			continue
		}
		if prefix, ok := strings.CutSuffix(pat, "*"); ok {
			if strings.HasPrefix(kind, prefix) {
				return true
			}
			continue
		}
		if kind == pat {
			return true
		}
	}
	return false
}

func (p DigestPolicy) matchesAlertPattern(e WakeException) bool {
	if len(p.AlertPatterns) == 0 {
		return false
	}
	haystacks := []string{
		strings.ToLower(e.Target),
		strings.ToLower(e.Summary),
		strings.ToLower(factString(e.Facts, FactAlertKey)),
		strings.ToLower(factString(e.Facts, "alert_name")),
		strings.ToLower(factString(e.Facts, "alert")),
		strings.ToLower(factString(e.Facts, "title")),
	}
	for _, raw := range p.AlertPatterns {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		for _, h := range haystacks {
			if h != "" && strings.Contains(h, pat) {
				return true
			}
		}
	}
	return false
}

// isDestructiveOrProd reports whether e carries destructive or production
// approval/change signals that must always escalate immediately.
func isDestructiveOrProd(e WakeException, flow, kind string, atRisk []string) bool {
	if hasAny(atRisk, sev1Classes) {
		return true
	}
	if e.Severity == WakeApproval && slices.Contains(immediateApprovalFlows, flow) {
		return true
	}
	if factBool(e.Facts, "destructive") || factBool(e.Facts, "has_destroy") ||
		factBool(e.Facts, "prod") || factBool(e.Facts, "production") {
		return true
	}
	for _, key := range []string{"plan_destroys", "destroy_count"} {
		if n, ok := factNumber(e.Facts[key]); ok && n > 0 {
			return true
		}
	}
	for _, key := range []string{"environment", "env", "target_env"} {
		switch normWord(factString(e.Facts, key)) {
		case "prod", "production":
			return true
		}
	}
	for _, key := range []string{"action_class", "change_type"} {
		switch normWord(factString(e.Facts, key)) {
		case "destructive", "destroy":
			return true
		}
	}
	if e.Severity == WakeApproval || strings.Contains(kind, "terraform") ||
		strings.Contains(strings.ToLower(e.Target), "terraform") ||
		strings.Contains(strings.ToLower(e.Summary), "terraform") {
		if hasDestructiveOrProdToken(kind, e.Target, e.Summary) {
			return true
		}
	}
	return false
}

func factBool(facts map[string]any, key string) bool {
	switch v := facts[key].(type) {
	case bool:
		return v
	case string:
		return normWord(v) == "true"
	}
	return false
}

// hasDestructiveOrProdToken checks tokenized text for destructive/production
// terms after removing explicit "non-destructive" / "nondestructive" phrases.
func hasDestructiveOrProdToken(texts ...string) bool {
	for _, raw := range texts {
		s := strings.ToLower(raw)
		s = strings.ReplaceAll(s, "non-destructive", " ")
		s = strings.ReplaceAll(s, "nondestructive", " ")
		for _, tok := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			switch tok {
			case "destructive", "destroy", "destroys", "prod", "production":
				return true
			}
		}
	}
	return false
}
