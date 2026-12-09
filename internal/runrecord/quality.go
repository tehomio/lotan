// Typed quality signals, the review rounds count and the pull-request facts:
// review findings from the run's last run.review_findings (Build) or the
// caller's review source (Research), and ci_red_first_push, foreign_commits,
// changes_requested and the PR from its run.pr_state polls.
//
// The blank line below keeps this header out of package-doc position: doc.go
// owns this package's doc comment.

package runrecord

import (
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// The run.pr_state keys the fold reads beside the RunPRState*Key ones.
const (
	prNumberKey         = "number"
	prStateKey          = "state"
	prReviewDecisionKey = "review_decision"
	// reviewChangesRequested is the GitHub review decision of a legacy
	// run.pr_state that requested changes.
	reviewChangesRequested = "CHANGES_REQUESTED"
)

// Review finding sources: the prefix of each ReviewFindingKeys key.
const (
	sourceBuild    = "build:"
	sourceResearch = "research:"
)

// qualityResult is what the quality stage gives the record.
type qualityResult struct {
	quality      Quality
	reviewRounds *int64
	pr           PR
	gaps         []string
}

// foldQuality derives the quality signals, review_rounds and pr of a run of
// the given workflow. topOutcome is the top-level invocation's end-report
// outcome, "" when it has none.
func foldQuality(evs []events.Event, workflow, topOutcome string, review *ReviewSource) qualityResult {
	var res qualityResult
	res.quality.ReviewFindings, res.reviewRounds, res.gaps = reviewOf(evs, workflow, review)
	var prStates []events.Event
	for _, e := range evs {
		if e.Event == events.RunPRState {
			prStates = append(prStates, e)
		}
	}
	res.quality.CIRedFirstPush = ciRedFirstPush(prStates)
	if res.quality.CIRedFirstPush == nil {
		res.gaps = addGap(res.gaps, GapQualityCIRedFirstPush)
	}
	res.quality.ForeignCommits = highest(prStates, events.RunPRStateForeignCommitsKey)
	if res.quality.ForeignCommits == nil {
		res.gaps = addGap(res.gaps, GapQualityForeignCommits)
	}
	res.quality.ChangesRequested = changesRequested(prStates)
	if res.quality.ChangesRequested == nil {
		res.gaps = addGap(res.gaps, GapQualityChangesRequested)
	}
	res.quality.DeployFailed, res.gaps = deployFailed(res.gaps, workflow, topOutcome)
	res.pr, res.gaps = prWithGap(res.gaps, prStates, workflow)
	return res
}

// deployFailed is deploy_failed for a Deploy run, from the top-level
// outcome, with its gap added to gaps when the outcome is missing. Other
// workflows have no deploy_failed and no gap.
func deployFailed(gaps []string, workflow, topOutcome string) (*bool, []string) {
	if workflow != WorkflowDeploy {
		return nil, gaps
	}
	if topOutcome == "" {
		return nil, addGap(gaps, GapQualityDeployFailed)
	}
	failed := topOutcome != OutcomeCompleted
	return &failed, gaps
}

// prWithGap is the run's pr, with the merge_sha gap added to gaps when a PR
// was observed, or the run is a Build, and no merge sha was.
func prWithGap(gaps []string, prStates []events.Event, workflow string) (PR, []string) {
	pr := prOf(prStates)
	if pr.MergeSHA == nil && (len(prStates) > 0 || workflow == WorkflowBuild) {
		gaps = addGap(gaps, GapPRMergeSHA)
	}
	return pr, gaps
}

// reviewOf returns review_findings and review_rounds with their gaps. Build
// reads the last run.review_findings, Research the caller's review source,
// Deploy has no source.
func reviewOf(evs []events.Event, workflow string, review *ReviewSource) (map[string]int64, *int64, []string) {
	switch workflow {
	case WorkflowBuild:
		last := -1
		for i, e := range evs {
			if e.Event == events.RunReviewFindings {
				last = i
			}
		}
		if last < 0 {
			return nil, nil, []string{GapQualityReviewFindings, GapCountReviewRounds}
		}
		return buildReview(evs[last].Data)
	case WorkflowResearch:
		if review == nil {
			return nil, nil, []string{GapQualityReviewFindings, GapCountReviewRounds}
		}
		findings, gaps := keepSource(review.Counts, sourceResearch)
		rounds := review.Rounds
		if rounds < 0 {
			return findings, nil, addGap(gaps, GapCountReviewRounds)
		}
		return findings, &rounds, gaps
	}
	return nil, nil, []string{GapCountReviewRounds}
}

// buildReview reads one run.review_findings event's counts and rounds.
func buildReview(data map[string]any) (map[string]int64, *int64, []string) {
	var (
		findings map[string]int64
		gaps     []string
	)
	if raw, ok := data[events.RunReviewFindingsCountsKey].(map[string]any); ok {
		counts := map[string]int64{}
		for k, v := range raw {
			n, ok := nonNegative(v)
			if !ok {
				gaps = addGap(gaps, GapQualityReviewFindings)
				continue
			}
			counts[k] = n
		}
		var dropped []string
		findings, dropped = keepSource(counts, sourceBuild)
		gaps = append(gaps, dropped...)
	} else {
		gaps = addGap(gaps, GapQualityReviewFindings)
	}
	var rounds *int64
	if n, ok := nonNegative(data[events.RunReviewFindingsRoundsKey]); ok {
		rounds = &n
	} else {
		gaps = addGap(gaps, GapCountReviewRounds)
	}
	return findings, rounds, gaps
}

// keepSource keeps the counts whose key is a ReviewFindingKeys key of the
// given source and is not negative; dropping any other key is the gap
// quality.review_findings. The result is never nil.
func keepSource(counts map[string]int64, source string) (map[string]int64, []string) {
	out := map[string]int64{}
	var gaps []string
	for k, n := range counts {
		if !strings.HasPrefix(k, source) || !slices.Contains(ReviewFindingKeys, k) || n < 0 {
			gaps = addGap(gaps, GapQualityReviewFindings)
			continue
		}
		out[k] = n
	}
	return out, gaps
}

// ciRedFirstPush reads first_push_ci from the first pr_state carrying it:
// true for failure, false for success, nil for any other value or none.
func ciRedFirstPush(prStates []events.Event) *bool {
	for _, e := range prStates {
		raw, present := e.Data[events.RunPRStateFirstPushCIKey]
		if !present {
			continue
		}
		ci, _ := raw.(string)
		var red bool
		switch model.CiState(ci) {
		case model.CiFailure:
			red = true
		case model.CiSuccess:
			red = false
		default:
			return nil
		}
		return &red
	}
	return nil
}

// highest is the highest non-negative integer value of key among prStates,
// or nil when none carries one.
func highest(prStates []events.Event, key string) *int64 {
	var best *int64
	for _, e := range prStates {
		if n, ok := nonNegative(e.Data[key]); ok && (best == nil || n > *best) {
			best = &n
		}
	}
	return best
}

// changesRequested is the highest integer changes_requested among prStates;
// on a journal whose pr_state events carry none, the number of times the
// legacy review_decision enters CHANGES_REQUESTED; nil without any pr_state.
func changesRequested(prStates []events.Event) *int64 {
	if len(prStates) == 0 {
		return nil
	}
	if n := highest(prStates, events.RunPRStateChangesRequestedKey); n != nil {
		return n
	}
	var entered int64
	prev := ""
	for _, e := range prStates {
		decision := str(e.Data, prReviewDecisionKey)
		if decision == reviewChangesRequested && prev != reviewChangesRequested {
			entered++
		}
		prev = decision
	}
	return &entered
}

// prOf reads the PR facts: the number of the last pr_state carrying one, the
// time of the first pr_state whose state is exactly merged, and the merge_sha
// of the last pr_state carrying one (never head_sha).
func prOf(prStates []events.Event) PR {
	var pr PR
	for _, e := range prStates {
		if n, ok := nonNegative(e.Data[prNumberKey]); ok {
			pr.Number = &n
		}
		if sha := str(e.Data, events.RunPRStateMergeSHAKey); sha != "" {
			pr.MergeSHA = &sha
		}
		if pr.MergedAt == nil && str(e.Data, prStateKey) == string(model.PrMerged) {
			if t, ok := events.ParseTS(e.TS); ok {
				at := t.UTC()
				pr.MergedAt = &at
			}
		}
	}
	return pr
}
