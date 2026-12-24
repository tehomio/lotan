package hubforge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/supervisorforge"
)

func TestMergeBlockersNamesUnmetRulesetRequirements(t *testing.T) {
	rules := []map[string]any{
		{"type": "deletion", "ruleset_id": 29077275, "ruleset_source": "tehomio/lotan"},
		{"type": "pull_request", "ruleset_id": 29077275, "ruleset_source": "tehomio/lotan", "parameters": map[string]any{
			"required_approving_review_count": 1, "require_last_push_approval": true,
		}},
		{"type": "required_status_checks", "ruleset_id": 29077275, "ruleset_source": "tehomio/lotan", "parameters": map[string]any{
			"required_status_checks": []map[string]any{{"context": "ci"}, {"context": "lint"}, {"context": "deploy-preview"}},
		}},
	}
	for _, tc := range []struct {
		name     string
		reviews  []map[string]any
		runs     []map[string]any
		statuses []map[string]any
		want     []string
	}{
		{
			name:    "unmet",
			reviews: []map[string]any{{"user": map[string]string{"login": "alice"}, "state": "APPROVED", "commit_id": sha('c')}},
			runs: []map[string]any{
				{"id": 1, "name": "ci", "status": "completed", "conclusion": "success"},
				{"id": 2, "name": "ci", "status": "in_progress"},
			},
			statuses: []map[string]any{{"context": "lint", "state": "failure"}},
			want: []string{
				"ruleset 29077275 (tehomio/lotan) requires 1 approving review(s) of the latest push; the pull request has 0",
				`ruleset 29077275 (tehomio/lotan): required check "ci" is in_progress on 0123456`,
				`ruleset 29077275 (tehomio/lotan): required status "lint" is failure on 0123456`,
				`ruleset 29077275 (tehomio/lotan): required check "deploy-preview" has not reported on 0123456`,
			},
		},
		{
			name:    "met",
			reviews: []map[string]any{{"user": map[string]string{"login": "alice"}, "state": "APPROVED", "commit_id": sha40}},
			runs: []map[string]any{
				{"id": 3, "name": "ci", "status": "completed", "conclusion": "success"},
				{"id": 4, "name": "deploy-preview", "status": "completed", "conclusion": "skipped"},
			},
			statuses: []map[string]any{{"context": "lint", "state": "success"}},
			want:     nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.json("GET /repos/tehomio/lotan/rules/branches/main", http.StatusOK, rules)
			g.json("GET /repos/tehomio/lotan/pulls/753/reviews", http.StatusOK, tc.reviews)
			g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/check-runs", http.StatusOK, map[string]any{"check_runs": tc.runs})
			g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/status", http.StatusOK, map[string]any{"state": "pending", "statuses": tc.statuses})
			c := newTestClient(t, g)
			got, err := c.PullRequests().MergeBlockers(context.Background(), repoLotan,
				supervisorforge.PRSummary{Number: 753, BaseRef: "main", HeadSHA: sha40})
			if err != nil {
				t.Fatalf("MergeBlockers: %v", err)
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("MergeBlockers =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestMergeBlockersNamesRuleTypesTheHubDoesNotJudge(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/rules/branches/main", http.StatusOK, []map[string]any{
		{"type": "deletion", "ruleset_id": 5},
		{"type": "non_fast_forward", "ruleset_id": 5},
		{"type": "required_signatures", "ruleset_id": 5},
		{"type": "code_scanning", "ruleset_id": 6},
	})
	got, err := newTestClient(t, g).PullRequests().MergeBlockers(context.Background(), repoLotan,
		supervisorforge.PRSummary{Number: 753, BaseRef: "main", HeadSHA: sha40})
	if err != nil {
		t.Fatalf("MergeBlockers: %v", err)
	}
	want := []string{
		"ruleset 5 requires signed commits (not checked by the hub)",
		`ruleset 6 has a "code_scanning" rule (not checked by the hub)`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("MergeBlockers =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMergeBlockersReadsEveryCheckRunPage(t *testing.T) {
	g := newFakeGitHub(t)
	g.json("GET /repos/tehomio/lotan/rules/branches/main", http.StatusOK, []map[string]any{
		{"type": "required_status_checks", "ruleset_id": 5, "parameters": map[string]any{
			"required_status_checks": []map[string]any{{"context": "ci"}},
		}},
	})
	g.handle("GET /repos/tehomio/lotan/commits/"+sha40+"/check-runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			writeJSON(w, http.StatusOK, map[string]any{"check_runs": []map[string]any{{"id": 2, "name": "ci", "status": "completed", "conclusion": "success"}}})
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/tehomio/lotan/commits/%s/check-runs?per_page=100&page=2>; rel="next"`, g.srv.URL, sha40))
		writeJSON(w, http.StatusOK, map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "other", "status": "completed", "conclusion": "success"}}})
	})
	g.json("GET /repos/tehomio/lotan/commits/"+sha40+"/status", http.StatusOK, map[string]any{"state": "pending", "statuses": []any{}})
	got, err := newTestClient(t, g).PullRequests().MergeBlockers(context.Background(), repoLotan,
		supervisorforge.PRSummary{Number: 753, BaseRef: "main", HeadSHA: sha40})
	if err != nil || len(got) != 0 {
		t.Fatalf("MergeBlockers = %q, %v; want none (ci passed on page 2)", got, err)
	}
}
