package supervisorflows

import (
	"context"
	"slices"
	"sync"
)

// FakeChoreBeads is an in-memory ChoreBeads for tests: the chores by
// repository, and the error ListErr returns for every listing when set.
type FakeChoreBeads struct {
	mu      sync.Mutex
	Chores  map[string][]ChoreBead
	ListErr error
}

// OpenChores implements ChoreBeads.
func (f *FakeChoreBeads) OpenChores(_ context.Context, repo string) ([]ChoreBead, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	return slices.Clone(f.Chores[repo]), nil
}

var _ ChoreBeads = (*FakeChoreBeads)(nil)
