// Package supervisorforge is the supervisor's gh wrapper for the operations
// that change a pull request or read a release: merge, title and body edits,
// close and reopen, the changed-file list, and release view and asset download.
//
// It exists apart from internal/forge and internal/github on purpose. Those
// are the scheduler's view of the forge and are NO MERGE BY DESIGN: the pane
// that wrote a change is the one that lands it, so nothing the scheduler can
// reach may merge or edit a pull request. These writes belong to the
// supervisor's deterministic flows alone, and internal/scheduler must never
// import this package, directly or transitively (boundary_test.go enforces it).
//
// MergePR is the sharpest write: it refuses an empty head SHA before gh runs
// and always passes --match-head-commit, so a commit pushed after CI was read
// is never merged unseen, and it never passes --delete-branch. The gh
// environment follows [forge] (host and local-only token_env) exactly as
// internal/forge does, and error text is scrubbed of the token before it
// leaves the package.
package supervisorforge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors of the branch-sync REST calls, shared by hubforge,
// hubsupervisor and hubserver without an import cycle between them.
var (
	// ErrUpdateBranchConflict means the base branch cannot be merged into the
	// pull request's branch without a conflict.
	ErrUpdateBranchConflict = errors.New("supervisorforge: update-branch: merge conflict")
	// ErrUpdateBranchHeadMismatch means the pull request's head moved past the
	// expected head SHA, so nothing was updated.
	ErrUpdateBranchHeadMismatch = errors.New("supervisorforge: update-branch: expected head SHA no longer matches")
	// ErrMarkReadyHeadMismatch means the pull request's head moved past the
	// expected head SHA, so it was not marked ready for review.
	ErrMarkReadyHeadMismatch = errors.New("supervisorforge: mark-ready: expected head SHA no longer matches")
	// ErrRateLimited is matched, via errors.Is, by every *RateLimitError.
	ErrRateLimited = errors.New("supervisorforge: forge rate limit reached")
)

// RateLimitError is a forge rate-limit answer. RetryAfter is how long to wait
// before the next call.
type RateLimitError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("%v: retry after %s", ErrRateLimited, e.RetryAfter)
	}
	return fmt.Sprintf("%v: retry after %s: %v", ErrRateLimited, e.RetryAfter, e.Err)
}

// Unwrap is the underlying forge error, when there is one.
func (e *RateLimitError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrRateLimited) true for a *RateLimitError.
func (e *RateLimitError) Is(target error) bool { return target == ErrRateLimited }

// MergeMethod is how gh lands a pull request.
type MergeMethod string

// The merge methods gh pr merge offers.
const (
	MergeSquash MergeMethod = "squash"
	MergeMerge  MergeMethod = "merge"
	MergeRebase MergeMethod = "rebase"
)

// PRSummary is one open pull request as ListOpenPRs reads it. Title, Body,
// Author and Labels are untrusted text: the caller scrubs and bounds them
// before they reach a prompt or a command line.
type PRSummary struct {
	Number  int
	HeadRef string
	BaseRef string
	HeadSHA string
	// BaseSHA is the head commit of BaseRef as the forge last reported it.
	BaseSHA string
	// HeadRepo is the "owner/name" full name of the repository that holds
	// HeadRef when the forge reported it (empty when unknown or a deleted fork).
	HeadRepo string
	// BaseRepo is the "owner/name" full name of the PR's base repository when
	// the forge reported it.
	BaseRepo string
	Title    string
	Body     string
	Author   string
	Labels   []string
	// Mergeable is "MERGEABLE", "CONFLICTING" or "UNKNOWN".
	Mergeable string
	// MergeStateStatus is "CLEAN", "BEHIND", "BLOCKED", "DIRTY", ...
	MergeStateStatus string
	// ChecksState folds the head's checks: "SUCCESS", "FAILURE", "PENDING",
	// or "" when no check reports.
	ChecksState string
	// ChecksHeld is set when ChecksState is "FAILURE" only because the forge
	// holds workflow runs for approval (GitHub's action_required on a bot's
	// pull request), so nothing has actually failed.
	ChecksHeld bool
	Draft      bool
	URL        string
	// MergedAt is when the pull request was merged, zero when not merged or omitted.
	MergedAt time.Time
}

// HeadInBaseRepo reports whether the forge confirmed that HeadRef lives in the
// pull request's base repository (not a fork). Missing or unknown repository
// metadata returns false (fail closed).
func (p PRSummary) HeadInBaseRepo() bool {
	head := strings.TrimSpace(p.HeadRepo)
	base := strings.TrimSpace(p.BaseRepo)
	return head != "" && base != "" && strings.EqualFold(head, base)
}

// ReleaseAsset is one file attached to a release.
type ReleaseAsset struct {
	Name string
	URL  string
	// Digest is "sha256:<hex>" when gh reports one, else empty.
	Digest string
}

// ReleaseView is one release as ViewRelease reads it.
type ReleaseView struct {
	TagName    string
	Draft      bool
	Prerelease bool
	Assets     []ReleaseAsset
}

// Client is the supervisor's gh write boundary. Every method runs gh in
// repoRoot. Implementations must be safe for concurrent use.
type Client interface {
	// ListOpenPRs lists open pull requests. A non-empty authors keeps the
	// pull requests by any of those logins; a non-empty labels keeps those
	// carrying at least one of them.
	ListOpenPRs(ctx context.Context, repoRoot string, authors, labels []string) ([]PRSummary, error)
	// PRFiles is the repo-relative paths a pull request changes.
	PRFiles(ctx context.Context, repoRoot string, number int) ([]string, error)
	// EditPRTitle replaces a pull request's title.
	EditPRTitle(ctx context.Context, repoRoot string, number int, title string) error
	// EditPRBody replaces a pull request's body.
	EditPRBody(ctx context.Context, repoRoot string, number int, body string) error
	// MergePR merges a pull request only while its head is still headSHA. An
	// empty or malformed headSHA is refused without running gh, and the head
	// branch is never deleted.
	MergePR(ctx context.Context, repoRoot string, number int, headSHA string, method MergeMethod) error
	// ClosePR closes a pull request, leaving comment first when non-empty.
	ClosePR(ctx context.Context, repoRoot string, number int, comment string) error
	// ReopenPR reopens a closed pull request.
	ReopenPR(ctx context.Context, repoRoot string, number int) error
	// ViewRelease reads the release tagged tag.
	ViewRelease(ctx context.Context, repoRoot string, tag string) (*ReleaseView, error)
	// DownloadReleaseAsset downloads the assets of release tag whose names
	// match the glob pattern into destDir.
	DownloadReleaseAsset(ctx context.Context, repoRoot string, tag, pattern, destDir string) error
}
