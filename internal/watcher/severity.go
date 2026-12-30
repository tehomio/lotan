package watcher

import (
	"encoding/json"
	"strings"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// ClassifySeverity returns SeveritySev1 when explicit alert-name texts or
// structured alert evidence (alertname/alert_name fields on evidence, labels,
// or breaches, or title inside a structured alert/breach object) describe a
// SMART/disk/ZFS/PBS storage or backup fault (ProxmoxSmart*,
// TruenasPoolUnhealthy / TrueNASPoolUnhealthy, TruenasScrubErrors /
// TrueNASScrubErrors, TruenasCriticalAlerts / TrueNASCriticalAlerts,
// PbsBackupStale, PbsVerifyFailed, or general storage/backup integrity faults)
// or when evidence carries an at_risk token matching "redundancy" or "data",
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
	if supervisorflows.HasRedundancyOrDataAtRisk(atRisk) {
		return SeveritySev1
	}
	for _, t := range texts {
		if strings.TrimSpace(t) != "" && supervisorflows.IsStorageBackupFault(false, t) {
			return SeveritySev1
		}
	}
	for _, t := range evTexts {
		if strings.TrimSpace(t) != "" && supervisorflows.IsStorageBackupFault(false, t) {
			return SeveritySev1
		}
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
	collectLabelsStringMap := func(labels map[string]string) {
		if v := strings.TrimSpace(labels["at_risk"]); v != "" {
			atRisk = append(atRisk, v)
		}
		for _, k := range []string{"alertname", "alert_name"} {
			if v := strings.TrimSpace(labels[k]); v != "" {
				texts = append(texts, v)
			}
		}
	}
	collectMap := func(m map[string]any, includeTitle bool) {
		atRisk = append(atRisk, collectStrings(m["at_risk"])...)
		keys := []string{"alertname", "alert_name"}
		if includeTitle {
			keys = append(keys, "title")
		}
		for _, k := range keys {
			texts = append(texts, collectStrings(m[k])...)
		}
		if labels, ok := m["labels"].(map[string]any); ok {
			atRisk = append(atRisk, collectStrings(labels["at_risk"])...)
			for _, k := range []string{"alertname", "alert_name"} {
				texts = append(texts, collectStrings(labels[k])...)
			}
		}
		if labels, ok := m["labels"].(map[string]string); ok {
			collectLabelsStringMap(labels)
		}
	}
	collectMap(ev, false)
	if alertObj, ok := ev["alert"].(map[string]any); ok {
		collectMap(alertObj, true)
	}
	switch breaches := ev["breaches"].(type) {
	case []any:
		for _, b := range breaches {
			if bm, ok := b.(map[string]any); ok {
				collectMap(bm, true)
			}
		}
	case []MetricSample:
		for _, b := range breaches {
			collectLabelsStringMap(b.Labels)
		}
	}
	return atRisk, texts
}
