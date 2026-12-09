package runrecord

import (
	"maps"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// prState is a run.pr_state carrying data.
func prState(sec int, data map[string]any) events.Event { return ev(sec, events.RunPRState, data) }

// buildRun folds a scheduler Build journal whose middle events are evs.
func buildRun(evs ...events.Event) Record {
	all := append([]events.Event{ev(0, events.RunClaimed, nil)}, evs...)
	all = append(all, ev(1000, events.RunArchived, nil))
	return Fold(journal(all...), Inputs{})
}

func TestMergedAtMatchesOnlyLowerCaseMerged(t *testing.T) {
	r := buildRun(
		prState(10, map[string]any{"number": int64(7), "state": "open"}),
		prState(20, map[string]any{"number": int64(7), "state": "MERGED"}),
		prState(30, map[string]any{"number": int64(7), "state": "merged", "merge_sha": "abc"}),
		prState(40, map[string]any{"number": int64(7), "state": "merged", "merge_sha": "abc"}),
	)
	if r.PR.MergedAt == nil || !r.PR.MergedAt.Equal(t0.Add(30*time.Second)) {
		t.Errorf("merged_at = %v, want the first lower-case merged poll", deref(r.PR.MergedAt))
	}
	if r.PR.Number == nil || *r.PR.Number != 7 || r.PR.MergeSHA == nil || *r.PR.MergeSHA != "abc" {
		t.Errorf("pr = %+v", r.PR)
	}

	upper := buildRun(prState(20, map[string]any{"number": int64(7), "state": "MERGED", "head_sha": "def"}))
	if upper.PR.MergedAt != nil || upper.PR.MergeSHA != nil {
		t.Errorf("upper-case MERGED gave merged_at %v, merge_sha %v", deref(upper.PR.MergedAt), deref(upper.PR.MergeSHA))
	}
	wantGaps(t, upper, GapPRMergeSHA)
}

func TestCIRedFirstPush(t *testing.T) {
	for _, tc := range []struct {
		name  string
		polls []map[string]any
		want  *bool
	}{
		{"absent", []map[string]any{{"ci": "failure"}}, nil},
		{"pending", []map[string]any{{"first_push_ci": "pending"}}, nil},
		{"first carrying it wins", []map[string]any{{}, {"first_push_ci": "failure"}, {"first_push_ci": "success"}}, ptr(true)},
		{"success", []map[string]any{{"first_push_ci": "success"}}, ptr(false)},
	} {
		var evs []events.Event
		for i, p := range tc.polls {
			evs = append(evs, prState(10+i, p))
		}
		r := buildRun(evs...)
		if (r.Quality.CIRedFirstPush == nil) != (tc.want == nil) ||
			tc.want != nil && *r.Quality.CIRedFirstPush != *tc.want {
			t.Errorf("%s: ci_red_first_push = %v, want %v", tc.name, deref(r.Quality.CIRedFirstPush), deref(tc.want))
		}
		if tc.want == nil {
			wantGaps(t, r, GapQualityCIRedFirstPush)
		}
	}
}

func TestChangesRequestedIsOneInteger(t *testing.T) {
	legacy := buildRun(
		prState(10, map[string]any{"review_decision": "CHANGES_REQUESTED"}),
		prState(20, map[string]any{"review_decision": "CHANGES_REQUESTED"}),
		prState(30, map[string]any{"review_decision": "APPROVED"}),
		prState(40, map[string]any{"review_decision": "CHANGES_REQUESTED"}),
	)
	wantCount(t, QualityChangesRequested, legacy.Quality.ChangesRequested, 2)

	counted := buildRun(
		prState(10, map[string]any{"changes_requested": int64(3), "foreign_commits": int64(2)}),
		prState(20, map[string]any{"changes_requested": int64(1), "foreign_commits": int64(0), "review_decision": "CHANGES_REQUESTED"}),
	)
	wantCount(t, QualityChangesRequested, counted.Quality.ChangesRequested, 3)
	wantCount(t, QualityForeignCommits, counted.Quality.ForeignCommits, 2)

	none := buildRun()
	if none.Quality.ChangesRequested != nil || none.Quality.ForeignCommits != nil {
		t.Errorf("no pr_state: changes_requested %v, foreign_commits %v", deref(none.Quality.ChangesRequested), deref(none.Quality.ForeignCommits))
	}
	wantGaps(t, none, GapQualityChangesRequested, GapQualityForeignCommits, GapPRMergeSHA)
}

func TestReviewFindingsByWorkflow(t *testing.T) {
	build := buildRun(
		ev(10, events.RunReviewFindings, map[string]any{"counts": map[string]any{"build:nit": int64(4)}, "rounds": int64(1)}),
		ev(20, events.RunReviewFindings, map[string]any{
			"counts": map[string]any{"build:must-fix": int64(1), "build:blocker": int64(5), "research:critical": int64(1)},
			"rounds": int64(3),
		}),
	)
	if want := map[string]int64{"build:must-fix": 1}; !maps.Equal(build.Quality.ReviewFindings, want) {
		t.Errorf("build review_findings = %v, want the last event's build keys %v", build.Quality.ReviewFindings, want)
	}
	wantCount(t, CountReviewRounds, build.Counts.ReviewRounds, 3)
	wantGaps(t, build, GapQualityReviewFindings)

	research := func(review *ReviewSource) Record {
		return Fold(journal(
			ev(0, events.RunClaimed, map[string]any{"workflow": "research"}),
			ev(10, events.RunReviewFindings, map[string]any{"counts": map[string]any{"build:nit": int64(4)}, "rounds": int64(9)}),
			ev(20, events.RunArchived, nil),
		), Inputs{Review: review})
	}
	r := research(&ReviewSource{Counts: map[string]int64{"research:material": 2, "build:nit": 1}, Rounds: 2})
	if want := map[string]int64{"research:material": 2}; !maps.Equal(r.Quality.ReviewFindings, want) {
		t.Errorf("research review_findings = %v, want %v from Inputs.Review", r.Quality.ReviewFindings, want)
	}
	wantCount(t, CountReviewRounds, r.Counts.ReviewRounds, 2)
	wantGaps(t, r, GapQualityReviewFindings)

	unobserved := research(nil)
	if unobserved.Quality.ReviewFindings != nil || unobserved.Counts.ReviewRounds != nil {
		t.Errorf("research without a review source: findings %v, rounds %v", unobserved.Quality.ReviewFindings, deref(unobserved.Counts.ReviewRounds))
	}
	wantGaps(t, unobserved, GapQualityReviewFindings, GapCountReviewRounds)
}

func TestDeployFailedFollowsTopLevelOutcome(t *testing.T) {
	deploy := func(outcome string) Record {
		return Fold(journal(
			ev(0, events.RunClaimed, nil),
			pos(10, "deploy.apply", "mol=D parent= step=d1"),
			pos(20, "deploy.end", "mol=D step=d2 outcome="+outcome),
			ev(30, events.RunArchived, nil),
		), Inputs{})
	}
	if r := deploy("completed"); r.Quality.DeployFailed == nil || *r.Quality.DeployFailed {
		t.Errorf("completed deploy: deploy_failed = %v", deref(r.Quality.DeployFailed))
	}
	failed := deploy("exhausted")
	if failed.Quality.DeployFailed == nil || !*failed.Quality.DeployFailed {
		t.Errorf("exhausted deploy: deploy_failed = %v", deref(failed.Quality.DeployFailed))
	}
	wantNoGaps(t, failed, GapQualityReviewFindings, GapPRMergeSHA)
	wantGaps(t, failed, GapCountReviewRounds)
	if b := buildRun(); b.Quality.DeployFailed != nil {
		t.Error("deploy_failed set on a build run")
	}
}
