package hubcloseout

import "sync"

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
