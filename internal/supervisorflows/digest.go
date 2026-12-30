package supervisorflows

import (
	"encoding/json"
	"path"
	"regexp"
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
	case e.Severity == WakeActionable:
		// Only batch wakes that would otherwise become operator needs_decision
		// escalations/approvals; leave autonomous diagnosis/bead-filing wakes
		// on their existing path.
		return false
	case flow == DigestFlowName, kind == DigestWakeSummary:
		return false
	case kind == WakeApprovalDecided, kind == AlertsWakeMCPPoll, kind == AlertsWakeResolvedRecheck:
		return false
	case flow == "question":
		return false
	case IsOwnerDecisionKind(e.Flow, e.Kind, factString(e.Facts, FactSuggestedAction)):
		return false
	case e.Severity == WakeApproval && kind == RenovateWakeMajorApproval:
		// Fail safe: Renovate major merge approvals may guard production,
		// deploys-on-merge, or stateful/live components and stay immediate.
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
		// configured non-destructive kind.
		return p.matchesKind(kind)
	}
	return p.matchesFlow(flow) || p.matchesKind(kind) || p.matchesAlertPattern(flow, e)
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

func (p DigestPolicy) matchesAlertPattern(flow string, e WakeException) bool {
	if flow != AlertsFlowName || len(p.AlertPatterns) == 0 {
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
	if strings.TrimSpace(factString(e.Facts, "never_unattended_hit")) != "" {
		return true
	}
	for _, key := range []string{"action_class", "change_type"} {
		switch normWord(factString(e.Facts, key)) {
		case "destructive", "destroy":
			return true
		}
	}
	if majorReason := strings.ToLower(factString(e.Facts, "major_reason")); majorReason != "" {
		if strings.Contains(majorReason, "deploys on merge") ||
			strings.Contains(majorReason, "stateful/live") ||
			strings.Contains(majorReason, "non-library/live") ||
			strings.Contains(majorReason, "failing closed") {
			return true
		}
	}
	if p := strings.ToLower(factString(e.Facts, "path")); p != "" && isSecretsPath(p, path.Base(p)) {
		return true
	}
	if hasProdWord(e.Summary) {
		return true
	}
	factDestructive, factTruncated, factTexts := scanFacts(e.Facts)
	if factDestructive || factTruncated {
		return true
	}
	texts := make([]string, 0, 3+len(factTexts))
	texts = append(texts, kind, e.Target, e.Summary)
	texts = append(texts, factTexts...)
	if hasDestructiveToken(texts...) {
		return true
	}
	if kind == RenovateWakeGuardrail {
		for _, t := range texts {
			if containsFold(t, "security policy") {
				return true
			}
		}
	}
	return false
}

// isConfigEchoFactKey reports whether key echoes configured guardrail token
// lists rather than describing the event itself.
func isConfigEchoFactKey(key string) bool {
	switch normWord(key) {
	case "never_unattended", "never_unattended_tokens", "guardrails", "guardrail_tokens":
		return true
	}
	return false
}

// isEnvFactKey reports whether key names an environment/stage field whose
// value should be checked for production tokens.
func isEnvFactKey(key string) bool {
	switch normWord(key) {
	case "environment", "env", "target_env", "stage", "tier", "deploy_env", "deployment_env", "cluster_env":
		return true
	}
	return false
}

// isDestructiveNumericKey reports whether a numeric fact key names a
// destructive count (destroy, delete, or replace).
func isDestructiveNumericKey(key string) bool {
	k := strings.ToLower(key)
	return strings.Contains(k, "destroy") || strings.Contains(k, "delete") || strings.Contains(k, "replace")
}

func isPositiveNumber(v any) bool {
	switch n := v.(type) {
	case int:
		return n > 0
	case int64:
		return n > 0
	case int32:
		return n > 0
	case uint:
		return n > 0
	case uint64:
		return n > 0
	case float64:
		return n > 0
	case float32:
		return n > 0
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f > 0
		}
	}
	return false
}

// scanFacts walks facts up to maxFactsDepth (matching WakeException.Normalize),
// skipping configuration-echo keys, checking nested destructive counts,
// guardrail hits, and environment/title production markers, and collecting
// remaining strings for destructive token scanning. Any value nested beyond
// maxFactsDepth sets truncated=true so callers fail safe.
func scanFacts(facts map[string]any) (destructive, truncated bool, texts []string) {
	if len(facts) == 0 {
		return false, false, nil
	}
	destructive, truncated = scanFactValue("", facts, 0, &texts)
	return destructive, truncated, texts
}

func scanFactValue(key string, v any, depth int, out *[]string) (destructive, truncated bool) {
	if depth > maxFactsDepth {
		return false, true
	}
	if v == nil || isConfigEchoFactKey(key) {
		return false, false
	}
	normKey := normWord(key)
	if normKey == "never_unattended_hit" {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return true, false
		}
	}
	if isDestructiveNumericKey(key) && isPositiveNumber(v) {
		return true, false
	}
	switch normKey {
	case "destructive", "has_destroy", "prod", "production":
		switch b := v.(type) {
		case bool:
			if b {
				return true, false
			}
		case string:
			if normWord(b) == "true" {
				return true, false
			}
		}
	}
	switch x := v.(type) {
	case string:
		if x != "" {
			if isEnvFactKey(key) && hasProdToken(x) {
				return true, false
			}
			if normKey == "title" && hasProdWord(x) {
				return true, false
			}
			*out = append(*out, x)
		}
	case []string:
		if len(x) > 0 && depth >= maxFactsDepth {
			return false, true
		}
		for _, s := range x {
			if s != "" {
				if isEnvFactKey(key) && hasProdToken(s) {
					return true, false
				}
				if normKey == "title" && hasProdWord(s) {
					return true, false
				}
				*out = append(*out, s)
			}
		}
	case []any:
		for _, elem := range x {
			d, tr := scanFactValue(key, elem, depth+1, out)
			if d || tr {
				return d, tr
			}
		}
	case map[string]any:
		for k, elem := range x {
			d, tr := scanFactValue(k, elem, depth+1, out)
			if d || tr {
				return d, tr
			}
		}
	case map[string]string:
		if len(x) > 0 && depth >= maxFactsDepth {
			return false, true
		}
		for k, s := range x {
			d, tr := scanFactValue(k, s, depth+1, out)
			if d || tr {
				return d, tr
			}
		}
	}
	return false, false
}

func containsFold(s, sub string) bool {
	return s != "" && strings.Contains(strings.ToLower(s), sub)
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

// zeroDestructiveCountRe strips explicit zero-count phrases such as
// "0 to destroy" or "0 replaced" so drift summaries with zero destroys are
// treated as non-destructive while any positive count (e.g. "3 to destroy")
// still triggers the destructive token check.
var zeroDestructiveCountRe = regexp.MustCompile(`\b0\s+(?:to\s+)?(?:destroy|destroys|destroyed|replace|replaces|replaced|delete|deletes|deleted)\b`)

// destructiveInfraPathRe matches Terraform file references (.tf / .tfvars) or
// terraform/ directory paths in any wake text or fact.
var destructiveInfraPathRe = regexp.MustCompile(`(?i)(?:terraform/|(?:^|[\s/\\("',;:])[^\s/\\("',;:]+\.tf(?:vars)?(?:$|[\s)"',;:]))`)

// prodWordRe matches standalone "prod" or "production" words in summary/title
// text without matching hyphenated or path-like slugs such as "alerts-prod" or
// "prod-overview".
var prodWordRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_/-])(?:prod|production)(?:$|[^a-z0-9_/-])`)

func hasProdWord(s string) bool {
	return s != "" && prodWordRe.MatchString(s)
}

func hasProdToken(s string) bool {
	if s == "" {
		return false
	}
	for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if tok == "prod" || tok == "production" {
			return true
		}
	}
	return false
}

// hasDestructiveToken checks tokenized text for destructive, secret, or
// destructive-infra path terms after removing explicit "non-destructive" /
// "nondestructive" and zero-count phrases.
func hasDestructiveToken(texts ...string) bool {
	for _, raw := range texts {
		if raw == "" {
			continue
		}
		s := strings.ToLower(raw)
		if destructiveInfraPathRe.MatchString(s) {
			return true
		}
		s = strings.ReplaceAll(s, "non-destructive", " ")
		s = strings.ReplaceAll(s, "nondestructive", " ")
		s = zeroDestructiveCountRe.ReplaceAllString(s, " ")
		for _, tok := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			switch tok {
			case "destructive", "destroy", "destroys", "destroyed",
				"replace", "replaces", "replaced", "replacement", "replacements",
				"delete", "deletes", "deleted", "deletion",
				"secret", "secrets":
				return true
			}
		}
	}
	return false
}
