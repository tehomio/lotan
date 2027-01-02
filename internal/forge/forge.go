// Package forge is the scheduler's view of the code forge hosting the
// repository: pull-request reads and CI verdicts, the epic integration pull
// request, ready-for-review metadata, and the review feedback a person leaves
// on an open pull request.
//
// The scheduler talks to a Forge and never to a forge's own command line, so a
// second forge (GitLab, Bitbucket) is one more adapter here and no change to
// the scheduler. GitHub and GitHub Enterprise Server are served by GitHub,
// which wraps the existing internal/github client.
//
// NO MERGE BY DESIGN, exactly as internal/github: the pane that wrote a change
// is the one that lands it.
//
// Review feedback is UNTRUSTED INPUT. A Forge returns comment text as the forge
// printed it; sanitizing, size-capping and isolating it from any command line
// is the caller's job (internal/scheduler/reviewloop.go).
package forge

import (
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/model"
)

// CreatePROptions is one pull request to open. Reviewers, Teams and Labels are
// applied after the create, best-effort.
type CreatePROptions struct {
	Head, Base, Title, Body  string
	Draft                    bool
	Reviewers, Teams, Labels []string
}

// ReviewComment is one piece of review feedback on a pull request: a review
// (State is the review state, Path empty) or an inline review comment (State
// "COMMENTED", Path and Line set).
type ReviewComment struct {
	ID, Author, Body, Path, State string
	Line                          int
	CreatedAt                     time.Time
	Resolved                      bool
}

// ReviewChangesRequested is the review State of a review that requests
// changes.
const ReviewChangesRequested = "CHANGES_REQUESTED"

// Forge is the operations the scheduler needs from a code forge.
//
// The reads carry no error, for the reason internal/github.Client documents: a
// failed read degrades to the pessimistic answer (nil, the pull request as
// given, CI unknown) and never to a green verdict. The writes, and the
// feedback read a decision is made on, carry one.
type Forge interface {
	// Name is the forge's type, as [forge] type spells it.
	Name() string
	// PullRequestForBranch is the most recent pull request whose head is
	// branch, or nil.
	PullRequestForBranch(branch string) *model.PullRequest
	// Refresh re-reads pr and attaches a CI verdict while it is open. A named
	// requiredChecks list judges only those checks; empty (or the single
	// entry "all") judges every check.
	Refresh(pr model.PullRequest, branch string, requiredChecks []string) model.PullRequest
	// CreatePullRequest opens a pull request and applies its review metadata.
	CreatePullRequest(opts CreatePROptions) (*model.PullRequest, error)
	// MarkReady takes a draft pull request out of draft.
	MarkReady(number int64) error
	// ApplyReviewMetadata requests reviewers and teams and adds labels.
	ApplyReviewMetadata(number int64, reviewers, teams, labels []string) error
	// ListReviewFeedback is the review feedback on pull request number
	// created after since, oldest first. Feedback written by the pull
	// request's own author is never returned.
	ListReviewFeedback(number int64, since time.Time) ([]ReviewComment, error)
	// ReplyToReviewComment answers one inline review comment.
	ReplyToReviewComment(number int64, commentID, body string) error
	// CIState reports the pessimistic CI verdict for headSHA on branch;
	// model.CiUnknown when nothing can be read.
	CIState(headSHA, branch string) model.CiState
	// WorkflowRunsForSHA returns every workflow run whose head commit is
	// exactly headSHA. ok is false when the runs could not be read.
	WorkflowRunsForSHA(headSHA string) (runs []github.WorkflowRun, ok bool)
	// WorkflowRunsForBranch returns up to limit workflow runs whose head
	// branch is exactly branch, newest first. ok is false when branch is
	// empty, limit is not positive, or the runs could not be read.
	WorkflowRunsForBranch(branch string, limit int) (runs []github.WorkflowRun, ok bool)
	// PullRequestsForBase lists up to limit pull requests into base in state
	// ("open", "closed", "merged" or "all"). ok is false when the list could
	// not be read.
	PullRequestsForBase(base, state string, limit int) (prs []github.PullRequestRef, ok bool)
}

// AllChecks is the required_checks value that judges every check.
const AllChecks = "all"

// NamedChecks reports whether requiredChecks names the checks to judge, as
// opposed to judging all of them (empty, or exactly "all").
func NamedChecks(requiredChecks []string) bool {
	return len(requiredChecks) > 0 && (len(requiredChecks) != 1 || requiredChecks[0] != AllChecks)
}
