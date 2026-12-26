package hubserver

import (
	"context"
	"slices"
	"strconv"
	"sync"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// fakeReleaseRuns is a release controller that records every request it is
// handed and answers with err (nil accepts). It also serves a fixed plan
// authorization and an optional plan approval refusal.
type fakeReleaseRuns struct {
	mu           sync.Mutex
	err          error
	calls        []string
	reviews      []ReleaseRunReview
	soaks        []ReleaseRunSoakAction
	resumeNotes  []string
	rerunReasons []string
	steps        []string
	plan         *releasetrain.PlanAuthorization
	planErr      error
	requests     []ReleaseRunRequest
	attached     []string
}

func (f *fakeReleaseRuns) record(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.err
}

func (f *fakeReleaseRuns) Attach(_ context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan, control []byte, by ReleaseRunActor) (ReleaseRunAttachment, error) {
	f.mu.Lock()
	f.attached = append(f.attached, string(control))
	f.mu.Unlock()
	if err := f.record("attach " + plan.PlanID + " by " + by.Name); err != nil {
		return ReleaseRunAttachment{}, err
	}
	return ReleaseRunAttachment{Run: hubstore.ReleaseRun{RunID: "run-of-" + plan.PlanID, PlanID: plan.PlanID, HubRepoID: repo.HubRepoID, State: hubstore.ReleaseRunPreparing}, Created: true}, nil
}

func (f *fakeReleaseRuns) Review(_ context.Context, run hubstore.ReleaseRun, rv ReleaseRunReview) error {
	f.mu.Lock()
	f.reviews = append(f.reviews, rv)
	f.mu.Unlock()
	return f.record("review " + run.RunID)
}

func (f *fakeReleaseRuns) Soak(_ context.Context, run hubstore.ReleaseRun, a ReleaseRunSoakAction) error {
	f.mu.Lock()
	f.soaks = append(f.soaks, a)
	f.mu.Unlock()
	return f.record("soak " + a.Action + " " + run.RunID)
}

func (f *fakeReleaseRuns) Resume(_ context.Context, run hubstore.ReleaseRun, by ReleaseRunActor, note string, retry bool) error {
	f.mu.Lock()
	f.resumeNotes = append(f.resumeNotes, note)
	f.mu.Unlock()
	call := "resume " + run.RunID + " by " + by.Name
	if retry {
		call += " retry"
	}
	return f.record(call)
}

func (f *fakeReleaseRuns) RerunFailedJobs(_ context.Context, run hubstore.ReleaseRun, workflowRunID int64, reason string, by ReleaseRunActor) error {
	f.mu.Lock()
	f.rerunReasons = append(f.rerunReasons, reason)
	f.mu.Unlock()
	return f.record("rerun-failed-jobs " + run.RunID + " " + strconv.FormatInt(workflowRunID, 10) + " by " + by.Name)
}

func (f *fakeReleaseRuns) Cancel(_ context.Context, run hubstore.ReleaseRun, by ReleaseRunActor, _ string) error {
	return f.record("cancel " + run.RunID + " by " + by.Name)
}

func (f *fakeReleaseRuns) Unfreeze(_ context.Context, run hubstore.ReleaseRun, by ReleaseRunActor, _ string) error {
	return f.record("unfreeze " + run.RunID + " by " + by.Name)
}

func (f *fakeReleaseRuns) UnfreezePlan(_ context.Context, plan hubstore.ReleasePlan, by ReleaseRunActor, _ string) error {
	return f.record("unfreeze plan " + plan.PlanID + " by " + by.Name)
}

func (f *fakeReleaseRuns) ConfirmStep(_ context.Context, run hubstore.ReleaseRun, step hubstore.ReleaseStep, by ReleaseRunActor, _ string) error {
	return f.record("confirm " + step.StepID + " by " + by.Name)
}

func (f *fakeReleaseRuns) StepReported(_ context.Context, _, stepID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, stepID)
}

func (f *fakeReleaseRuns) OpenRequests(context.Context, hubstore.ReleaseRun) ([]ReleaseRunRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests), nil
}

func (f *fakeReleaseRuns) PlanAuthorization(context.Context, hubstore.Repo) (*releasetrain.PlanAuthorization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.plan, nil
}

func (f *fakeReleaseRuns) CheckPlanApproval(context.Context, hubstore.Repo, hubstore.ReleasePlan) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.planErr
}

func (f *fakeReleaseRuns) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeReleaseRuns) reported() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.steps)
}
