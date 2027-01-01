package hubsupervisor_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeReleaseForge scripts a repository's open PRs, their post-merge state and
// the release workflow runs, and records every forge call in order.
type fakeReleaseForge struct {
	// open is what the PR list and the hydration return.
	open []supervisorforge.PRSummary
	// got answers GetPR by number (a merged PR carries its merge SHA).
	got      map[int]fakeGotPR
	runs     map[string][]github.WorkflowRun
	releases map[string]*supervisorforge.ReleaseView
	// base is the base branch head.
	base      string
	mergeErr  error
	listErr   error
	closeErr  error
	reopenErr error

	calls    []string
	hydrated []int
	// onClose runs inside ClosePR, to observe what was persisted before it.
	onClose func(number int)
	// onList runs inside the PR list, i.e. after the manager read its store
	// snapshot, to play a concurrent writer such as the Hub's approval merge.
	onList func()
}

// failingReleaseStore fails the release PR writes of the states in failStates.
type failingReleaseStore struct {
	hubstore.Store
	failStates map[string]bool
}

func (s failingReleaseStore) UpsertReleasePR(ctx context.Context, pr hubstore.ReleasePR) error {
	if s.failStates[pr.State] {
		return errors.New("disk full")
	}
	return s.Store.UpsertReleasePR(ctx, pr)
}

type freezeBetweenReadAndWriteStore struct {
	hubstore.Store
	mu       sync.Mutex
	planID   string
	frozen   bool
	freezeAt time.Time
}

func (f *freezeBetweenReadAndWriteStore) UpdateReleasePlanIfState(ctx context.Context, p hubstore.ReleasePlan, expectedState string) error {
	f.mu.Lock()
	shouldFreeze := !f.frozen && p.PlanID == f.planID && p.State != hubstore.ReleasePlanFrozen
	if shouldFreeze {
		f.frozen = true
	}
	f.mu.Unlock()
	if shouldFreeze {
		// Simulate another writer freezing the plan between transition()'s
		// GetReleasePlan read and its UpdateReleasePlanIfState write.
		cur, err := f.GetReleasePlan(ctx, p.PlanID)
		if err == nil {
			prev := cur.State
			cur.State = hubstore.ReleasePlanFrozen
			cur.FreezeReason = "emergency freeze"
			cur.UpdatedAt = f.freezeAt
			_ = f.Store.UpdateReleasePlanIfState(ctx, cur, prev)
		}
	}
	return f.Store.UpdateReleasePlanIfState(ctx, p, expectedState)
}

type fakeGotPR struct {
	pr     supervisorforge.PRSummary
	sha    string
	merged bool
}

func (f *fakeReleaseForge) ListOpenPRSummaries(context.Context, hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	f.calls = append(f.calls, "list")
	if f.onList != nil {
		f.onList()
	}
	return f.open, f.listErr
}

func (f *fakeReleaseForge) HydratePRs(_ context.Context, _ hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error) {
	for _, pr := range prs {
		f.hydrated = append(f.hydrated, pr.Number)
	}
	return prs, nil
}

func (f *fakeReleaseForge) GetPR(_ context.Context, _ hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error) {
	f.calls = append(f.calls, fmt.Sprintf("get %d", number))
	g := f.got[number]
	return g.pr, g.sha, g.merged, nil
}

func (f *fakeReleaseForge) BranchHeadSHA(context.Context, hubstore.Repo, string) (string, error) {
	return f.base, nil
}

func (f *fakeReleaseForge) ClosePR(_ context.Context, _ hubstore.Repo, number int, _ string) error {
	f.calls = append(f.calls, fmt.Sprintf("close %d", number))
	if f.onClose != nil {
		f.onClose(number)
	}
	return f.closeErr
}

func (f *fakeReleaseForge) ReopenPR(_ context.Context, _ hubstore.Repo, number int) error {
	f.calls = append(f.calls, fmt.Sprintf("reopen %d", number))
	return f.reopenErr
}

func (f *fakeReleaseForge) MergePR(_ context.Context, _ hubstore.Repo, req hubcloseout.MergeRequest) error {
	f.calls = append(f.calls, fmt.Sprintf("merge %d", req.Number))
	return f.mergeErr
}

func (f *fakeReleaseForge) WorkflowRunsForSHA(_ context.Context, _ hubstore.Repo, sha string) ([]github.WorkflowRun, error) {
	f.calls = append(f.calls, "runs "+sha)
	return f.runs[sha], nil
}

func (f *fakeReleaseForge) ViewRelease(_ context.Context, _ hubstore.Repo, tag string) (*supervisorforge.ReleaseView, error) {
	f.calls = append(f.calls, "release "+tag)
	if rel, ok := f.releases[tag]; ok {
		return rel, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeReleaseForge) count(call string) int {
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}
