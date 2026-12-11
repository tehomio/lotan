package forge

import (
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

const headSHA = "abc123"

func openPR() string {
	return `{"number":7,"url":"https://ghe/7","state":"OPEN","isDraft":false,"headRefOid":"` + headSHA + `"}`
}

func TestForgeGitHubRoutesGhToTheConfiguredHostWithTheLocalToken(t *testing.T) {
	t.Setenv("CORP_GH_TOKEN", "s3cret")
	runner := &process.RecordingRunner{}
	cfg := config.DefaultForge()
	cfg.Host, cfg.TokenEnv = "github.corp.internal", "CORP_GH_TOKEN"

	NewGitHub(cfg, runner, "/repo").PullRequestForBranch("sched/a1")

	opts := runner.OptionsMatching("gh", "pr", "list")
	if len(opts) != 1 {
		t.Fatalf("gh pr list calls = %d, want 1", len(opts))
	}
	env := opts[0].Env
	if env["GH_HOST"] != "github.corp.internal" || env["GH_TOKEN"] != "s3cret" || env["GH_ENTERPRISE_TOKEN"] != "s3cret" {
		t.Errorf("gh env GH_HOST=%q GH_TOKEN=%q GH_ENTERPRISE_TOKEN=%q; want the host and the token",
			env["GH_HOST"], env["GH_TOKEN"], env["GH_ENTERPRISE_TOKEN"])
	}
	if env["PATH"] == "" {
		t.Error("the gh environment dropped the inherited PATH")
	}

	plain := &process.RecordingRunner{}
	NewGitHub(config.DefaultForge(), plain, "/repo").PullRequestForBranch("sched/a1")
	if got := plain.OptionsMatching("gh", "pr", "list")[0].Env; got != nil {
		t.Errorf("default [forge] gh env = %v, want nil (inherit)", got)
	}
}

func TestForgeGitHubRequiredChecksJudgeOnlyTheNamedChecks(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"}, openPR(), 0)
	runner.Register([]string{"gh", "run", "list"}, `[
		{"headSha":"`+headSHA+`","status":"completed","conclusion":"success","databaseId":2,"workflowDatabaseId":1,"workflowName":"unit-tests"},
		{"headSha":"`+headSHA+`","status":"completed","conclusion":"failure","databaseId":3,"workflowDatabaseId":2,"workflowName":"advisory"}]`, 0)
	runner.Register([]string{"gh", "api"}, `{"state":"success","statuses":[{"context":"snyk","state":"success"}]}`, 0)
	g := NewGitHub(config.DefaultForge(), runner, "/repo")
	pr := model.NewPullRequest(7)

	for _, tc := range []struct {
		name     string
		required []string
		want     model.CiState
	}{
		{"named passing check", []string{"unit-tests"}, model.CiSuccess},
		{"named status context", []string{"unit-tests", "snyk"}, model.CiSuccess},
		{"named check not reported yet", []string{"unit-tests", "e2e"}, model.CiPending},
		{"all checks", []string{AllChecks}, model.CiFailure},
		{"no declaration", nil, model.CiFailure},
	} {
		if got := g.Refresh(pr, "sched/a1", tc.required).CI; got != tc.want {
			t.Errorf("%s: CI = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestForgeGitHubAppliesReviewersTeamsAndLabels(t *testing.T) {
	runner := &process.RecordingRunner{}
	g := NewGitHub(config.DefaultForge(), runner, "/repo")

	if err := g.ApplyReviewMetadata(7, []string{"alice"}, []string{"org/platform"}, []string{"ready"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"gh", "pr", "edit", "7", "--add-reviewer=alice,org/platform", "--add-label=ready"}
	if calls := runner.CallsMatching("gh", "pr", "edit"); len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("gh pr edit calls = %v, want [%v]", calls, want)
	}
	if err := g.ApplyReviewMetadata(7, nil, nil, nil); err != nil || len(runner.CallsMatching("gh", "pr", "edit")) != 1 {
		t.Errorf("empty metadata ran gh or failed: %v", err)
	}
}

func TestForgeGitHubListsHumanReviewFeedbackSinceTheCursor(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api", "repos/{owner}/{repo}/pulls/7"}, `{"user":{"login":"run-bot","type":"User"}}`, 0)
	runner.Register([]string{"gh", "api", "repos/{owner}/{repo}/pulls/7/reviews?per_page=100"}, `[
		{"id":1,"user":{"login":"alice","type":"User"},"body":"","state":"CHANGES_REQUESTED","submitted_at":"2026-01-01T10:00:00Z"},
		{"id":2,"user":{"login":"bob","type":"User"},"body":"lgtm","state":"APPROVED","submitted_at":"2026-01-01T10:01:00Z"},
		{"id":3,"user":{"login":"run-bot","type":"User"},"body":"done","state":"COMMENTED","submitted_at":"2026-01-01T10:02:00Z"}]`, 0)
	runner.Register([]string{"gh", "api", "repos/{owner}/{repo}/pulls/7/comments?per_page=100"}, `[
		{"id":10,"user":{"login":"carol","type":"User"},"body":"rename this","path":"a.go","line":3,"created_at":"2026-01-01T09:30:00Z"},
		{"id":11,"user":{"login":"lint[bot]","type":"Bot"},"body":"style","path":"a.go","line":4,"created_at":"2026-01-01T09:40:00Z"},
		{"id":12,"user":{"login":"carol","type":"User"},"body":"old","path":"a.go","line":1,"created_at":"2026-01-01T08:00:00Z"}]`, 0)
	g := NewGitHub(config.DefaultForge(), runner, "/repo")

	got, err := g.ListReviewFeedback(7, time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var summary []string
	for _, c := range got {
		summary = append(summary, c.Author+":"+c.State+":"+c.Path)
	}
	want := []string{"carol:COMMENTED:a.go", "alice:CHANGES_REQUESTED:"}
	if !slices.Equal(summary, want) {
		t.Errorf("feedback = %v, want %v", summary, want)
	}

	failing := &process.RecordingRunner{}
	failing.Register([]string{"gh", "api"}, "", 1)
	if _, err := NewGitHub(config.DefaultForge(), failing, "/repo").ListReviewFeedback(7, time.Time{}); err == nil {
		t.Error("a failing gh api read returned no error")
	}
}
