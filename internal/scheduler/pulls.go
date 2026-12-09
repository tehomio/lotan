// Phase 5: refreshing pull request and CI state for every live run, so the
// panes and the report say what is open. The scheduler WATCHES pull
// requests; it never merges one.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// refreshPullRequests re-reads each active run's pull request and journals
// what changed.
//
// github.Client's signatures (Refresh, PullRequestForBranch) have no error
// return at all, so there is nothing to catch here — a lookup simply cannot
// fail this way.
func (s *Scheduler) refreshPullRequests(board model.Board, report *TickReport) error {
	for _, run := range board.Active() {
		if run.Branch == "" {
			continue
		}
		// UNTESTED ROUTE SELECTION, RECORDED RATHER THAN FAKED: whether this
		// takes the Refresh branch or the PullRequestForBranch branch is
		// not observable through github.Fake, which reads BOTH from the
		// same ByBranch map keyed only by branch — Refresh returns
		// ByBranch[branch] when present (else pr unchanged), and
		// PullRequestForBranch returns the identical entry. A fixture
		// that populates ByBranch cannot tell which of the two methods
		// was actually called, because they answer identically whenever
		// there is (or is not) an entry for that branch; the Fake has no
		// call-recording field for either. Discriminating this would need
		// a change to internal/github's Fake.
		var current *model.PullRequest
		if run.PR != nil && run.PR.Number != 0 {
			refreshed := s.Github.Refresh(*run.PR, run.Branch)
			current = &refreshed
		} else {
			current = s.Github.PullRequestForBranch(run.Branch)
		}
		if current == nil {
			continue
		}
		s.proveFirstPush(current, run.PR)
		if pullsUnchanged(*current, run.PR) {
			continue
		}
		if _, err := s.Store.Record(run.RunID, events.RunPRState, prPayload(*current), events.ActorScheduler); err != nil {
			return err
		}
		report.Add("pr", run.RunID, fmt.Sprintf("PR#%d %s/%s", current.Number, current.State, current.CI))
	}
	return nil
}

// proveFirstPush carries the first-push facts onto current, the PR the poll
// just read, from existing, the PR the board already holds (nil when the board
// has none).
//
// With no PR on the board yet, current is the run's first sight of its pull
// request: FirstHeadSHA is set to its head only when that sight is provably the
// first push — createdAt non-zero and within one poll interval of now (and not
// in the future), and exactly one commit. Otherwise FirstHeadSHA stays empty
// for the life of the PR, because a later poll can no longer prove which head
// was first. On every later poll both facts are copied from the board, and
// FirstPushCI is set once, when the head is still FirstHeadSHA and CI has
// reached a terminal verdict; a head that moved first leaves it empty forever.
func (s *Scheduler) proveFirstPush(current, existing *model.PullRequest) {
	if existing == nil {
		if s.provablyFirstPush(current) {
			current.FirstHeadSHA = current.HeadSHA
		}
	} else {
		current.FirstHeadSHA = existing.FirstHeadSHA
		current.FirstPushCI = existing.FirstPushCI
	}
	if firstPushCIPending(current) {
		current.FirstPushCI = current.CI
	}
}

// provablyFirstPush reports whether current, seen for the first time, can only
// be the run's first push: createdAt non-zero and within one poll interval of
// now (and not in the future), and exactly one commit.
func (s *Scheduler) provablyFirstPush(current *model.PullRequest) bool {
	if current.CreatedAt.IsZero() || current.Commits != 1 {
		return false
	}
	interval := time.Duration(s.Config.PollIntervalSeconds * float64(time.Second))
	age := s.Clock().Sub(current.CreatedAt)
	return age >= 0 && age <= interval
}

// firstPushCIPending reports whether FirstPushCI should be set now: it is still
// empty, the head is still FirstHeadSHA, and CI has reached a terminal verdict.
func firstPushCIPending(current *model.PullRequest) bool {
	terminal := current.CI == model.CiSuccess || current.CI == model.CiFailure
	return current.FirstPushCI == "" && current.FirstHeadSHA != "" &&
		current.HeadSHA == current.FirstHeadSHA && terminal
}

// pullsUnchanged reports whether current is the same pull request run
// already carries, as the journal sees it: the seven original fields plus
// first_head_sha, first_push_ci, foreign_commits, changes_requested and
// merge_sha. CreatedAt and Commits are poll-only and never journaled, so they
// are not compared — a poll that only moved them journals nothing.
func pullsUnchanged(current model.PullRequest, existing *model.PullRequest) bool {
	if existing == nil {
		return false
	}
	current.CreatedAt, current.Commits = existing.CreatedAt, existing.Commits
	return current == *existing
}
