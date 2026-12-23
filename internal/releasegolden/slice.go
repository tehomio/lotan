package releasegolden

import (
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/bench"
)

const (
	componentMatchBonus = 20
	maxRecencyBonus     = 15
	recencyWindowDays   = 90.0
)

// RankedTask pairs a selected Tier B agentic regression task with its
// deterministic priority score breakdown.
type RankedTask struct {
	Task           bench.Task `json:"-"`
	TaskID         string     `json:"task_id"`
	Priority       int        `json:"priority"`
	RiskScore      int        `json:"risk_score"`
	ComponentMatch bool       `json:"component_match"`
	RecencyBonus   int        `json:"recency_bonus"`
	CreatedAt      time.Time  `json:"created_at,omitempty"`
}

// SelectTierBSlice deterministically selects and ranks active agentic
// regression tasks by:
//
//	priority = risk_weight*10 + (20 if any component matches changedFiles) + recency_bonus(0..15 for age <= 90d)
//
// Ties break by created_at DESC, then task.ID ASC. When maxTasks <= 0, all
// matching tasks are returned (used for full nightly runs).
func SelectTierBSlice(tasks []bench.Task, changedFiles []string, maxTasks int, now time.Time) []RankedTask {
	normalizedFiles := normalizeChangedFiles(changedFiles)
	ranked := make([]RankedTask, 0, len(tasks))

	for _, t := range tasks {
		if t.Regression == nil {
			continue
		}
		if t.Regression.RegressionTier != bench.RegressionTierAgentic {
			continue
		}
		if t.Regression.Status != bench.RegressionStatusActive {
			continue
		}
		weight := t.Regression.RiskWeight
		if weight <= 0 {
			weight = bench.DefaultRegressionRiskWeight
		}
		riskScore := weight * 10
		matched := matchesAnyComponent(t.Regression.Components, normalizedFiles)
		compBonus := 0
		if matched {
			compBonus = componentMatchBonus
		}
		var createdAt time.Time
		if t.Regression.CreatedAt != "" {
			if parsed, err := time.Parse(time.RFC3339, t.Regression.CreatedAt); err == nil {
				createdAt = parsed.UTC()
			}
		}
		recBonus := computeRecencyBonus(createdAt, now)
		ranked = append(ranked, RankedTask{
			Task:           t,
			TaskID:         t.ID,
			Priority:       riskScore + compBonus + recBonus,
			RiskScore:      riskScore,
			ComponentMatch: matched,
			RecencyBonus:   recBonus,
			CreatedAt:      createdAt,
		})
	}

	slices.SortFunc(ranked, func(a, b RankedTask) int {
		if a.Priority != b.Priority {
			return b.Priority - a.Priority // priority DESC
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.After(b.CreatedAt) {
				return -1 // created_at DESC
			}
			return 1
		}
		return strings.Compare(a.TaskID, b.TaskID) // task.ID ASC
	})

	if maxTasks > 0 && len(ranked) > maxTasks {
		ranked = ranked[:maxTasks]
	}
	return ranked
}

func computeRecencyBonus(createdAt, now time.Time) int {
	if createdAt.IsZero() || now.IsZero() {
		return 0
	}
	age := now.Sub(createdAt)
	if age <= 0 {
		return maxRecencyBonus
	}
	days := age.Hours() / 24.0
	if days > recencyWindowDays {
		return 0
	}
	bonus := int(math.Round(float64(maxRecencyBonus) * (1.0 - days/recencyWindowDays)))
	return max(0, min(maxRecencyBonus, bonus))
}

func normalizeChangedFiles(files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		clean := strings.TrimPrefix(strings.ToLower(filepath.ToSlash(strings.TrimSpace(f))), "./")
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func matchesAnyComponent(components, files []string) bool {
	if len(components) == 0 || len(files) == 0 {
		return false
	}
	for _, rawComp := range components {
		comp := strings.Trim(strings.ToLower(filepath.ToSlash(strings.TrimSpace(rawComp))), "/")
		if comp == "" {
			continue
		}
		for _, f := range files {
			if fileMatchesComponent(f, comp) {
				return true
			}
		}
	}
	return false
}

func fileMatchesComponent(file, comp string) bool {
	if strings.Contains(comp, "/") {
		return file == comp || strings.HasPrefix(file, comp+"/")
	}
	segments := strings.Split(file, "/")
	for i, seg := range segments {
		if seg == comp {
			return true
		}
		if i == len(segments)-1 {
			stem := strings.TrimSuffix(seg, filepath.Ext(seg))
			if stem == comp || strings.HasPrefix(stem, comp+"_") || strings.HasPrefix(stem, comp+"-") {
				return true
			}
		}
	}
	return false
}
