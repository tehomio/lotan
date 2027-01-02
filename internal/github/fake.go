package github

import (
	"strings"

	"github.com/tehomio/lotan/internal/model"
)

// FakeCreated is one CreatePullRequest call a Fake recorded.
type FakeCreated struct {
	Head, Base, Title, Body string
}

// Fake is a scripted Client for tests: pre-populate ByBranch and drive the
// scheduler against it without a real gh.
//
// A NON-test file on purpose — fake.go, not fake_test.go — because PRs .4/.6
// import it from their own packages to drive the reconciler against a fake
// GitHub, and Go cannot import a _test.go file across packages.
//
// THE FAKE HAS NO MERGE METHOD, mirroring the real CLI: landing a pull
// request belongs to the pane that wrote it, never to the scheduler.
//
// NO NON-TEST FILE OUTSIDE THIS ONE NAMES AN EXPORTED PACKAGE-LEVEL
// SYMBOL THIS FILE DECLARES — enforced by
// internal/beads/fake_containment_test.go, which scans every fake.go in
// the module. This file's UNEXPORTED package-level names are guarded
// too, but only within package github: a non-test file here that names
// one of this file's unexported package-level helpers is reported.
// Methods are outside every symbol set, and so is this file itself,
// which the guard never scans against its own symbols. The one
// exemption inside the scope is the blank compile-time assertion of
// *Fake in github.go's grouped var block, which asserts a type and
// constructs nothing.
type Fake struct {
	// The pull-request quality knobs (CreatedAt, Commits, ForeignCommits,
	// ChangesRequested, MergeSHA on the model.PullRequest entry) are scripted
	// through ByBranch itself: an entry carries exactly what toPullRequest
	// would have decoded from a gh record. FirstHeadSHA and FirstPushCI are the
	// scheduler's own proofs, not gh's, so a scripted entry leaves them empty.
	//
	// ByBranch is keyed-lookup-only — a plain Go map on purpose. Nothing
	// ranges over it; every access is PullRequestForBranch/Refresh's own
	// lookup by branch name.
	ByBranch map[string]model.PullRequest
	// Created records every successful CreatePullRequest call, in order.
	Created []FakeCreated
	// CreateErr, when non-nil, is returned by CreatePullRequest, which then
	// records and creates nothing.
	CreateErr error
	// CI scripts CIState by head SHA; an absent SHA reads model.CiUnknown.
	CI map[string]model.CiState
	// RunsBySHA scripts WorkflowRunsForSHA by head SHA.
	RunsBySHA map[string][]WorkflowRun
	// RunsByBranch scripts WorkflowRunsForBranch by branch name.
	RunsByBranch map[string][]WorkflowRun
	// RunsDown makes WorkflowRunsForSHA and WorkflowRunsForBranch report
	// ok=false, as a gh outage does.
	RunsDown bool
	// Pulls scripts PullRequestsForBase: every entry whose BaseRefName and
	// State match the query, in order, up to the limit.
	Pulls []PullRequestRef
	// PullsDown makes PullRequestsForBase report ok=false.
	PullsDown bool
}

// NewFake builds an empty Fake.
func NewFake() *Fake {
	return &Fake{ByBranch: map[string]model.PullRequest{}}
}

// PullRequestForBranch returns a pointer to the ByBranch entry for branch,
// or nil when there is none.
func (f *Fake) PullRequestForBranch(branch string) *model.PullRequest {
	pr, ok := f.ByBranch[branch]
	if !ok {
		return nil
	}
	return &pr
}

// Refresh returns the ByBranch entry for branch when there is one, or pr
// unchanged otherwise — a fake has no CI to consult, so it never merges in a
// verdict.
func (f *Fake) Refresh(pr model.PullRequest, branch string) model.PullRequest {
	if entry, ok := f.ByBranch[branch]; ok {
		return entry
	}
	return pr
}

// CreatePullRequest records the call and scripts an open pull request for
// head into ByBranch (numbered one past the number of creates so far), unless
// CreateErr is set.
func (f *Fake) CreatePullRequest(head, base, title, body string) (*model.PullRequest, error) {
	if f.CreateErr != nil {
		return nil, f.CreateErr
	}
	f.Created = append(f.Created, FakeCreated{Head: head, Base: base, Title: title, Body: body})
	pr := model.NewPullRequest(int64(len(f.Created)))
	if f.ByBranch == nil {
		f.ByBranch = map[string]model.PullRequest{}
	}
	f.ByBranch[head] = pr
	return &pr, nil
}

// CIState returns the scripted verdict for headSHA, or model.CiUnknown.
func (f *Fake) CIState(headSHA, _ string) model.CiState {
	if state, ok := f.CI[headSHA]; ok {
		return state
	}
	return model.CiUnknown
}

// WorkflowRunsForSHA returns a copy of the scripted runs for headSHA, or
// (nil, false) when RunsDown is set.
func (f *Fake) WorkflowRunsForSHA(headSHA string) ([]WorkflowRun, bool) {
	if f.RunsDown {
		return nil, false
	}
	return append([]WorkflowRun{}, f.RunsBySHA[headSHA]...), true
}

// WorkflowRunsForBranch returns up to limit scripted runs for branch, or
// (nil, false) when RunsDown is set or the query is malformed.
func (f *Fake) WorkflowRunsForBranch(branch string, limit int) ([]WorkflowRun, bool) {
	if f.RunsDown || branch == "" || limit <= 0 {
		return nil, false
	}
	src := f.RunsByBranch[branch]
	if len(src) > limit {
		src = src[:limit]
	}
	return append([]WorkflowRun{}, src...), true
}

// PullRequestsForBase returns the scripted Pulls into base in state ("all"
// matches every state), at most limit of them, or (nil, false) when
// PullsDown is set or the query is malformed (empty base or state,
// non-positive limit), like *CLI.
func (f *Fake) PullRequestsForBase(base, state string, limit int) ([]PullRequestRef, bool) {
	if f.PullsDown || base == "" || state == "" || limit <= 0 {
		return nil, false
	}
	out := []PullRequestRef{}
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
