package github

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

// qualityPRJSON builds one gh pr record as `gh pr view --json <PRFields>`
// prints it: upper-case state, mergeCommit null while open, commits[] each with
// an authors[] list, reviews[] each with a state. The tails are spliced in as
// raw JSON so a case can say exactly what gh would.
func qualityPRJSON(state, head, createdAt, author, commits, reviews, mergeCommit string) string {
	return `{"number":531,"url":"https://example/531","state":"` + state + `",` +
		`"isDraft":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"",` +
		`"headRefOid":"` + head + `","headRefName":"sched/a1","createdAt":"` + createdAt + `",` +
		`"author":` + author + `,"commits":` + commits + `,"reviews":` + reviews + `,` +
		`"mergeCommit":` + mergeCommit + `}`
}

const (
	runAuthor     = `{"login":"run-bot"}`
	ownCommit     = `{"oid":"c1","authors":[{"login":"run-bot","email":"bot@example.com"}]}`
	foreignCommit = `{"oid":"c2","authors":[{"login":"somebody-else","email":"else@example.com"}]}`
	// unlinkedCommit's author has an email but no GitHub login, which gh prints
	// as an empty string.
	unlinkedCommit = `{"oid":"c3","authors":[{"login":"","email":"stranger@example.com"}]}`
	// coAuthored is own work with a foreign co-author: one of its authors is
	// the PR author, so it is not foreign.
	coAuthored = `{"oid":"c4","authors":[{"login":"somebody-else","email":"else@example.com"},` +
		`{"login":"run-bot","email":"bot@example.com"}]}`
)

func viewQualityPR(t *testing.T, record string) model.PullRequest {
	t.Helper()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"}, record, 0)
	pr := NewCLI(runner, "").Refresh(model.NewPullRequest(531), "sched/a1")
	return pr
}

func TestQualityFieldsAreReadFromTheRecord(t *testing.T) {
	record := qualityPRJSON("OPEN", "abc123", "2026-07-28T11:59:30Z", runAuthor,
		`[`+ownCommit+`,`+foreignCommit+`,`+unlinkedCommit+`,`+coAuthored+`]`,
		`[{"state":"COMMENTED"},{"state":"CHANGES_REQUESTED"},{"state":"APPROVED"},{"state":"CHANGES_REQUESTED"}]`,
		`null`)
	pr := viewQualityPR(t, record)

	if want := time.Date(2026, 7, 28, 11, 59, 30, 0, time.UTC); !pr.CreatedAt.Equal(want) {
		t.Errorf("CreatedAt = %v, want %v", pr.CreatedAt, want)
	}
	if pr.Commits != 4 {
		t.Errorf("Commits = %d, want 4", pr.Commits)
	}
	// Exactly one commit is foreign: c2. c1 and c4 carry the PR author, and c3
	// has no login at all so it cannot be called foreign.
	if pr.ForeignCommits != 1 {
		t.Errorf("ForeignCommits = %d, want 1", pr.ForeignCommits)
	}
	if pr.ChangesRequested != 2 {
		t.Errorf("ChangesRequested = %d, want 2 (an integer count of CHANGES_REQUESTED reviews)", pr.ChangesRequested)
	}
	if pr.MergeSHA != "" {
		t.Errorf("MergeSHA = %q, want empty while the PR is open (mergeCommit is null)", pr.MergeSHA)
	}
}

func TestAMergedRecordCarriesTheMergeCommitNotTheHead(t *testing.T) {
	record := qualityPRJSON("MERGED", "headh", "2026-07-28T11:59:30Z", runAuthor,
		`[`+ownCommit+`]`, `[]`, `{"oid":"mergem"}`)
	pr := viewQualityPR(t, record)

	if pr.State != model.PrMerged {
		t.Errorf("State = %s, want merged", pr.State)
	}
	if pr.MergeSHA != "mergem" || pr.HeadSHA != "headh" {
		t.Errorf("MergeSHA = %q HeadSHA = %q, want mergem and headh kept apart", pr.MergeSHA, pr.HeadSHA)
	}
}

func TestAnOpenRecordWithAMergeCommitDoesNotCarryAMergeSHA(t *testing.T) {
	record := qualityPRJSON("OPEN", "headh", "2026-07-28T11:59:30Z", runAuthor,
		`[`+ownCommit+`]`, `[]`, `{"oid":"mergem"}`)
	if pr := viewQualityPR(t, record); pr.MergeSHA != "" {
		t.Errorf("MergeSHA = %q, want empty: only a merged PR has a merge SHA", pr.MergeSHA)
	}
}

func TestAnUnparseableCreatedAtReadsAsZero(t *testing.T) {
	record := qualityPRJSON("OPEN", "abc123", "yesterday", runAuthor, `[`+ownCommit+`]`, `[]`, `null`)
	if pr := viewQualityPR(t, record); !pr.CreatedAt.IsZero() {
		t.Errorf("CreatedAt = %v, want zero on a parse failure", pr.CreatedAt)
	}
}

func TestANullAuthorCountsNoForeignCommits(t *testing.T) {
	record := qualityPRJSON("OPEN", "abc123", "2026-07-28T11:59:30Z", `null`,
		`[`+foreignCommit+`]`, `[]`, `null`)
	pr := viewQualityPR(t, record)
	if pr.Commits != 1 || pr.ForeignCommits != 0 {
		t.Errorf("Commits = %d ForeignCommits = %d, want 1 and 0 with no author to compare against",
			pr.Commits, pr.ForeignCommits)
	}
}
