package watcher

import (
	"encoding/json"
	"strings"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// ClassifySeverity returns SeveritySev1 when texts or evidence describe a
// SMART/disk/ZFS/PBS storage or backup fault (ProxmoxSmart*,
// TruenasPoolUnhealthy, TruenasScrubErrors, TruenasCriticalAlerts,
// PbsBackupStale, PbsVerifyFailed, or general storage/backup integrity faults)
// or when evidence carries an at_risk value containing redundancy or data,
// regardless of the base severity word (for example warning, sev2, or sev3).
// Otherwise it returns base unchanged.
func ClassifySeverity(base Severity, texts []string, evidence map[string]any, evidenceJSON string) Severity {
	if base == SeveritySev1 {
		return SeveritySev1
	}
	ev := evidence
	if len(ev) == 0 && strings.TrimSpace(evidenceJSON) != "" {
		_ = json.Unmarshal([]byte(evidenceJSON), &ev)
	}
	atRisk, evTexts := extractEvidenceSeveritySignals(ev)
	for _, r := range atRisk {
		lower := strings.ToLower(strings.TrimSpace(r))
		if strings.Contains(lower, supervisorflows.AtRiskRedundancy) || strings.Contains(lower, supervisorflows.AtRiskData) {
			return SeveritySev1
		}
	}
	allTexts := make([]string, 0, len(texts)+len(evTexts))
	allTexts = append(allTexts, texts...)
	allTexts = append(allTexts, evTexts...)
	if supervisorflows.IsStorageBackupFault(false, allTexts...) {
		return SeveritySev1
	}
	return base
}

func extractEvidenceSeveritySignals(ev map[string]any) (atRisk []string, texts []string) {
	if len(ev) == 0 {
		return nil, nil
	}
	collectStrings := func(v any) []string {
		switch x := v.(type) {
		case string:
			if s := strings.TrimSpace(x); s != "" {
				return []string{s}
			}
		case []string:
			return x
		case []any:
			var out []string
			for _, item := range x {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, s)
				}
			}
			return out
		}
		return nil
	}
	collectMap := func(m map[string]any) {
		atRisk = append(atRisk, collectStrings(m["at_risk"])...)
		for _, k := range []string{"alertname", "alert_name", "title", "fingerprint_hint"} {
			texts = append(texts, collectStrings(m[k])...)
		}
		if labels, ok := m["labels"].(map[string]any); ok {
			atRisk = append(atRisk, collectStrings(labels["at_risk"])...)
			for _, k := range []string{"alertname", "alert_name", "title"} {
				texts = append(texts, collectStrings(labels[k])...)
			}
		}
		if labels, ok := m["labels"].(map[string]string); ok {
			if v := strings.TrimSpace(labels["at_risk"]); v != "" {
				atRisk = append(atRisk, v)
			}
			for _, k := range []string{"alertname", "alert_name", "title"} {
				if v := strings.TrimSpace(labels[k]); v != "" {
					texts = append(texts, v)
				}
			}
		}
	}
	collectMap(ev)
	if breaches, ok := ev["breaches"].([]any); ok {
		for _, b := range breaches {
			if bm, ok := b.(map[string]any); ok {
				collectMap(bm)
			}
		}
	}
	return atRisk, texts
}
