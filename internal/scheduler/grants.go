// Gate-aware {grants}, and the lifecycle resolution a claim records.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
)

// LifecycleResolver resolves the effective lifecycle for a bead carrying
// labels (gate:* and handoff:* select among the allowed tokens). nil on a
// Scheduler means no lifecycle policy: runs claim without a recorded gate and
// keep the merged-pr grants and reap condition they always had.
type LifecycleResolver func(labels []string) (lifecycleconfig.Effective, error)

// RepoLifecycle resolves repoRoot's layered lifecycle declaration afresh on
// every call, so an edit to any layer reaches the next claim.
func RepoLifecycle(repoRoot string) LifecycleResolver {
	return func(labels []string) (lifecycleconfig.Effective, error) {
		opts, err := config.LifecycleOptions(repoRoot)
		if err != nil {
			return lifecycleconfig.Effective{}, err
		}
		opts.Labels = labels
		return lifecycleconfig.ResolveLayered(opts)
	}
}

// resolveLifecycle is the Scheduler's resolver result, or false when none is
// wired. A resolution failure is KindConfig: it is a declaration a person must
// fix, never something to paper over with the merged-pr default, which would
// over-authorise a worker whose repository stops short of a merge.
func (s *Scheduler) resolveLifecycle(labels []string) (lifecycleconfig.Effective, bool, error) {
	if s.Lifecycle == nil {
		return lifecycleconfig.Effective{}, false, nil
	}
	eff, err := s.Lifecycle(labels)
	if err != nil {
		return lifecycleconfig.Effective{}, false, errs.Configf("lifecycle: %v", err)
	}
	return eff, true, nil
}

// renovateFixLabel marks a bead the Renovate flow files to repair a Renovate
// PR's checks. Such a bead ends with green checks: the Renovate flow, under
// its own rules and approval card, is the only one that merges the PR.
const renovateFixLabel = "renovate-fix"

// renovateFixGate keeps a renovate-fix bead short of a merge whoever filed
// it: one with no canonical gate:* label is claimed under gate:ready-pr, and
// one carrying any case/space variant of gate:merged-pr is refused. Other
// beads' labels pass unchanged.
func renovateFixGate(labels []string) ([]string, error) {
	var hasRenovateFix, gated, hasMergedPR bool
	for _, label := range labels {
		norm := strings.ToLower(strings.TrimSpace(label))
		if norm == renovateFixLabel {
			hasRenovateFix = true
			continue
		}
		if token, ok := strings.CutPrefix(norm, "gate:"); ok && strings.TrimSpace(token) == "merged-pr" {
			hasMergedPR = true
		}
		if _, ok := lifecycleconfig.GateLabel(label); ok {
			gated = true
		}
	}
	if !hasRenovateFix {
		return labels, nil
	}
	if hasMergedPR {
		return nil, errs.Configf("a %s bead never merges (the Renovate flow does): drop its gate:merged-pr label", renovateFixLabel)
	}
	if gated {
		return labels, nil
	}
	return append(slices.Clone(labels), "gate:ready-pr"), nil
}

// claimGate is the terminal gate a Build claim for a bead with labels is
// recorded under; "" when no lifecycle is wired.
func (s *Scheduler) claimGate(labels []string) (string, error) {
	labels, err := renovateFixGate(labels)
	if err != nil {
		return "", err
	}
	eff, ok, err := s.resolveLifecycle(labels)
	if err != nil || !ok {
		return "", err
	}
	return eff.TerminalGate.Value, nil
}

// grantsFor is the {grants} sentence for a Build pane whose run was claimed
// under gate ("" for a run whose claim recorded none: it is resolved from the
// declaration without labels). With no lifecycle wired it is GrantsSentence.
func (s *Scheduler) grantsFor(gate string) (string, error) {
	eff, ok, err := s.resolveLifecycle(nil)
	if err != nil || !ok {
		return config.GrantsSentence, err
	}
	if gate != "" {
		eff.TerminalGate.Value = gate
	}
	return GrantsSentenceFor(eff, s.Config.Git), nil
}

// GrantsSentenceFor is the {grants} sentence for a Build run under eff's
// terminal gate. merged-pr under the default squash strategy is
// config.GrantsSentence byte for byte; every gate short of a merge forbids the
// merge explicitly.
func GrantsSentenceFor(eff lifecycleconfig.Effective, gitCfg config.GitPolicy) string {
	switch eff.TerminalGate.Value {
	case "ready-pr":
		return config.GrantsReadyPR + readyForReviewClause(eff.TerminalGate.ReadyForReview) + config.GrantsGateTail
	case "draft-pr":
		return config.GrantsDraftPR + config.GrantsGateTail
	case "commit":
		return config.GrantsCommit + config.GrantsGateTail
	}
	// merged-pr, and the zero value of an Effective that names no gate.
	if strategy := gitCfg.MergeStrategy; strategy != "" && strategy != "squash" {
		return config.GrantsSentence + config.GrantsMergeMethodLead + strategy + config.GrantsMergeMethodTail
	}
	return config.GrantsSentence
}

// readyForReviewClause spells out the declared ready_for_review conditions, or
// "" when none is declared.
func readyForReviewClause(ready map[string]any) string {
	var parts []string
	switch checks := ready["required_checks"].(type) {
	case string:
		parts = append(parts, "required checks: "+checks)
	case []string:
		if len(checks) != 0 {
			parts = append(parts, "required checks: "+strings.Join(checks, ", "))
		}
	}
	for _, key := range []string{"reviewers", "teams", "labels"} {
		if values, _ := ready[key].([]string); len(values) != 0 {
			parts = append(parts, fmt.Sprintf("%s: %s", key, strings.Join(values, ", ")))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return config.GrantsReadyForReviewLead + strings.Join(parts, "; ")
}
