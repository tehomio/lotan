package hubserver

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/tehomio/lotan/internal/hubstore"
)

// errUnreadable is the read error unreadableStore returns.
var errUnreadable = errors.New("database is locked")

// unreadableStore is a hub store whose release train or release plan reads
// fail while the matching switch is on.
type unreadableStore struct {
	hubstore.Store
	trains atomic.Bool
	plans  atomic.Bool
}

func (s *unreadableStore) GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error) {
	if s.trains.Load() {
		return hubstore.ReleaseTrain{}, errUnreadable
	}
	return s.Store.GetReleaseTrain(ctx, hubRepoID)
}

func (s *unreadableStore) GetReleasePlan(ctx context.Context, planID string) (hubstore.ReleasePlan, error) {
	if s.plans.Load() {
		return hubstore.ReleasePlan{}, errUnreadable
	}
	return s.Store.GetReleasePlan(ctx, planID)
}

func (s *unreadableStore) ListReleasePlans(ctx context.Context, f hubstore.ReleasePlanFilter) ([]hubstore.ReleasePlan, error) {
	if s.plans.Load() {
		return nil, errUnreadable
	}
	return s.Store.ListReleasePlans(ctx, f)
}
