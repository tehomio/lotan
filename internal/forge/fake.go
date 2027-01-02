package forge

import (
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/model"
)

// FakeMetadata is one ApplyReviewMetadata call a Fake recorded.
type FakeMetadata struct {
	Number                   int64
	Reviewers, Teams, Labels []string
}

// Fake is a scripted Forge for tests. A non-test file so other packages' tests
// can drive the scheduler against it; no non-test file names its symbols
// (internal/beads/fake_containment_test.go).
type Fake struct {
	// ByBranch is the pull request each branch reads as (keyed lookup only).
	ByBranch map[string]model.PullRequest
	// Created records every successful CreatePullRequest, in order.
	Created []CreatePROptions
	// CreateErr, when non-nil, fails CreatePullRequest.
	CreateErr error
	// Feedback is each pull request's review feedback, oldest first.
	Feedback map[int64][]ReviewComment
	// FeedbackErr, when non-nil, fails ListReviewFeedback.
	FeedbackErr error
	// Metadata records every ApplyReviewMetadata call; MetadataErr fails them.
	Metadata    []FakeMetadata
	MetadataErr error
	// Ready records every MarkReady call.
	Ready []int64
	// RequiredChecks is the requiredChecks of the last Refresh.
	RequiredChecks []string
	// CI scripts CIState by head SHA; an absent SHA reads model.CiUnknown.
	CI map[string]model.CiState
	// RunsBySHA scripts WorkflowRunsForSHA by head SHA; RunsDown reports ok=false.
	RunsBySHA map[string][]github.WorkflowRun
	// RunsByBranch scripts WorkflowRunsForBranch by branch name; RunsDown
	// and BranchRunsDown report ok=false.
	RunsByBranch   map[string][]github.WorkflowRun
	RunsDown       bool
	BranchRunsDown bool
	// Pulls scripts PullRequestsForBase; PullsDown reports ok=false.
	Pulls     []github.PullRequestRef
	PullsDown bool
}

var _ Forge = (*Fake)(nil)

// NewFake builds an empty Fake.
func NewFake() *Fake {
	return &Fake{ByBranch: map[string]model.PullRequest{}, Feedback: map[int64][]ReviewComment{}}
}

// Name is "fake".
func (f *Fake) Name() string { return "fake" }

// PullRequestForBranch is the ByBranch entry, or nil.
func (f *Fake) PullRequestForBranch(branch string) *model.PullRequest {
	pr, ok := f.ByBranch[branch]
	if !ok {
		return nil
	}
	return &pr
}

// Refresh is the ByBranch entry, or pr unchanged.
func (f *Fake) Refresh(pr model.PullRequest, branch string, requiredChecks []string) model.PullRequest {
	f.RequiredChecks = requiredChecks
	if entry, ok := f.ByBranch[branch]; ok {
		return entry
	}
	return pr
}

// CreatePullRequest records opts and scripts an open pull request for its
// head, numbered one past the creates so far.
func (f *Fake) CreatePullRequest(opts CreatePROptions) (*model.PullRequest, error) {
	if f.CreateErr != nil {
		return nil, f.CreateErr
	}
	f.Created = append(f.Created, opts)
	pr := model.NewPullRequest(int64(len(f.Created)))
	pr.IsDraft = opts.Draft
	if f.ByBranch == nil {
		f.ByBranch = map[string]model.PullRequest{}
	}
	f.ByBranch[opts.Head] = pr
	if err := f.ApplyReviewMetadata(pr.Number, opts.Reviewers, opts.Teams, opts.Labels); err != nil {
		return &pr, &MetadataError{Err: err}
	}
	return &pr, nil
}

// MarkReady records number.
func (f *Fake) MarkReady(number int64) error {
	f.Ready = append(f.Ready, number)
	return nil
}

// ApplyReviewMetadata records a call with anything to apply.
func (f *Fake) ApplyReviewMetadata(number int64, reviewers, teams, labels []string) error {
	if len(reviewers)+len(teams)+len(labels) == 0 {
		return nil
	}
	if f.MetadataErr != nil {
		return f.MetadataErr
	}
	f.Metadata = append(f.Metadata, FakeMetadata{Number: number, Reviewers: reviewers, Teams: teams, Labels: labels})
	return nil
}

// ListReviewFeedback is number's scripted feedback created after since.
func (f *Fake) ListReviewFeedback(number int64, since time.Time) ([]ReviewComment, error) {
	if f.FeedbackErr != nil {
		return nil, f.FeedbackErr
	}
	out := []ReviewComment{}
	for _, c := range f.Feedback[number] {
		if c.CreatedAt.After(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

// ReplyToReviewComment does nothing.
func (f *Fake) ReplyToReviewComment(int64, string, string) error { return nil }

// CIState returns the scripted verdict for headSHA, or model.CiUnknown.
func (f *Fake) CIState(headSHA, _ string) model.CiState {
	if state, ok := f.CI[headSHA]; ok {
		return state
	}
	return model.CiUnknown
}

// WorkflowRunsForSHA returns a copy of the scripted runs for headSHA, or
// (nil, false) when RunsDown is set.
func (f *Fake) WorkflowRunsForSHA(headSHA string) ([]github.WorkflowRun, bool) {
	if f.RunsDown {
		return nil, false
	}
	return append([]github.WorkflowRun{}, f.RunsBySHA[headSHA]...), true
}

// WorkflowRunsForBranch returns up to limit scripted runs for branch, or
// (nil, false) when RunsDown or BranchRunsDown is set or the query is
// malformed.
func (f *Fake) WorkflowRunsForBranch(branch string, limit int) ([]github.WorkflowRun, bool) {
	if f.RunsDown || f.BranchRunsDown || branch == "" || limit <= 0 {
		return nil, false
	}
	src := f.RunsByBranch[branch]
	if len(src) > limit {
		src = src[:limit]
	}
	return append([]github.WorkflowRun{}, src...), true
}

// PullRequestsForBase returns the scripted Pulls into base in state ("all"
// matches every state), at most limit of them, or (nil, false) when PullsDown
// is set or the query is malformed.
func (f *Fake) PullRequestsForBase(base, state string, limit int) ([]github.PullRequestRef, bool) {
	if f.PullsDown || base == "" || state == "" || limit <= 0 {
		return nil, false
	}
	out := []github.PullRequestRef{}
	for _, pr := range f.Pulls {
		if len(out) >= limit {
			break
		}
		if pr.BaseRefName != base {
			continue
		}
		if state != "all" && !strings.EqualFold(state, string(pr.State)) {
			continue
		}
		out = append(out, pr)
	}
	return out, true
}
