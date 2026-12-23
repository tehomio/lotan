package hubcloseout

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/hubstore"
)

// FakePublisher records every drains notification. For tests only; no
// non-test file names it.
type FakePublisher struct {
	mu    sync.Mutex
	repos []string
}

var _ Publisher = (*FakePublisher)(nil)

// PublishDrains records hubRepoID.
func (f *FakePublisher) PublishDrains(hubRepoID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos = append(f.repos, hubRepoID)
}

// Published is every hub_repo_id published, in order.
func (f *FakePublisher) Published() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.repos...)
}

// FakeReverter is a canned commit reverter. For tests only; no non-test file
// names it.
type FakeReverter struct {
	mu       sync.Mutex
	requests []RevertRequest
	// Result and Err are what every RevertCommit answers.
	Result RevertResult
	Err    error
}

// RevertCommit records req and answers the canned result.
func (f *FakeReverter) RevertCommit(_ context.Context, _ hubstore.Repo, req RevertRequest) (RevertResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return f.Result, f.Err
}

// Requests is every RevertCommit request, in order.
func (f *FakeReverter) Requests() []RevertRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]RevertRequest(nil), f.requests...)
}
