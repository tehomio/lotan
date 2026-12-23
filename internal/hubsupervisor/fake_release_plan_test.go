package hubsupervisor_test

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// fakePlanSource plays the release controller: it answers every repository
// with the plan authorization the test set.
type fakePlanSource struct {
	mu   sync.Mutex
	plan *releasetrain.PlanAuthorization
}

var _ hubsupervisor.ReleasePlanSource = (*fakePlanSource)(nil)

func (f *fakePlanSource) PlanAuthorization(context.Context, hubstore.Repo) (*releasetrain.PlanAuthorization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plan == nil {
		return nil, nil
	}
	p := *f.plan
	return &p, nil
}

func (f *fakePlanSource) set(fn func(p *releasetrain.PlanAuthorization)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.plan)
}
