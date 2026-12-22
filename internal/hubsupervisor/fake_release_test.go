package hubsupervisor_test

import (
	"context"
	"fmt"
	"sync"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeReleaseForge scripts the open PRs of one repository, the closed or
// merged ones, workflow runs by SHA and per-call errors, and records every
// write the ReleasePRManager makes.
type fakeReleaseForge struct {
	mu sync.Mutex

	open      []supervisorforge.PRSummary
	gone      map[int]fakeGonePR
	base      string
	runs      map[string][]github.WorkflowRun
	updateErr map[int]error
	mergeErr  error
	listErr   error
	reopenErr error
	// onHydrate runs once, after the manager read its snapshot and before it
	// handles any PR: it simulates a concurrent Hub write.
	onHydrate func()
	closed    map[int]supervisorforge.PRSummary

	hydrated []int
	updates  []int
	closes   []int
	reopens  []int
	merges   []int
	getPRs   []int
	runReads []string
}

type fakeGonePR struct {
	merged bool
	sha    string
}

func (f *fakeReleaseForge) ListOpenPRSummaries(context.Context, hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]supervisorforge.PRSummary(nil), f.open...), nil
}

func (f *fakeReleaseForge) HydratePRs(_ context.Context, _ hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error) {
	if hook := f.onHydrate; hook != nil {
		f.onHydrate = nil
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range prs {
		f.hydrated = append(f.hydrated, pr.Number)
	}
	return prs, nil
}

func (f *fakeReleaseForge) GetPR(_ context.Context, _ hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getPRs = append(f.getPRs, number)
	g, ok := f.gone[number]
	if !ok {
		return supervisorforge.PRSummary{}, "", false, fmt.Errorf("fake: PR %d is not gone", number)
	}
	return supervisorforge.PRSummary{Number: number}, g.sha, g.merged, nil
}

func (f *fakeReleaseForge) BranchHeadSHA(context.Context, hubstore.Repo, string) (string, error) {
	return f.base, nil
}

func (f *fakeReleaseForge) UpdateBranch(_ context.Context, _ hubstore.Repo, number int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, number)
	return f.updateErr[number]
}

func (f *fakeReleaseForge) ClosePR(_ context.Context, _ hubstore.Repo, number int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes = append(f.closes, number)
	for i, pr := range f.open {
		if pr.Number == number {
			if f.closed == nil {
				f.closed, f.gone = map[int]supervisorforge.PRSummary{}, map[int]fakeGonePR{}
			}
			f.closed[number] = pr
			f.gone[number] = fakeGonePR{}
			f.open = append(f.open[:i], f.open[i+1:]...)
			break
		}
	}
	return nil
}

func (f *fakeReleaseForge) ReopenPR(_ context.Context, _ hubstore.Repo, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reopens = append(f.reopens, number)
	if f.reopenErr != nil {
		return f.reopenErr
	}
	if pr, ok := f.closed[number]; ok {
		f.open = append(f.open, pr)
		delete(f.closed, number)
		delete(f.gone, number)
	}
	return nil
}

// MergePR merges the PR: it leaves the open list as a merged PR.
func (f *fakeReleaseForge) MergePR(_ context.Context, _ hubstore.Repo, req hubcloseout.MergeRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mergeErr != nil {
		return f.mergeErr
	}
	f.merges = append(f.merges, req.Number)
	for i, pr := range f.open {
		if pr.Number == req.Number {
			f.open = append(f.open[:i], f.open[i+1:]...)
			break
		}
	}
	if f.gone == nil {
		f.gone = map[int]fakeGonePR{}
	}
	f.gone[req.Number] = fakeGonePR{merged: true, sha: fmt.Sprintf("%039d%d", 0, req.Number)}
	return nil
}

func (f *fakeReleaseForge) WorkflowRunsForSHA(_ context.Context, _ hubstore.Repo, sha string) ([]github.WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runReads = append(f.runReads, sha)
	return f.runs[sha], nil
}

// setHead moves the head of open PR number to sha.
func (f *fakeReleaseForge) setHead(number int, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.open {
		if f.open[i].Number == number {
			f.open[i].HeadSHA = sha
		}
	}
}
