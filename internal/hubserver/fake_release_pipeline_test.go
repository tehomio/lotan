package hubserver

import (
	"context"
	"sync"

	"github.com/tehomio/lotan/internal/hubstore"
)

type freezeRetryStore struct {
	hubstore.Store
	mu       sync.Mutex
	bumped   bool
	targetID string
}

func (f *freezeRetryStore) UpdateReleasePlanIfState(ctx context.Context, p hubstore.ReleasePlan, expectedState string) error {
	f.mu.Lock()
	shouldBump := !f.bumped && p.PlanID == f.targetID && p.State == hubstore.ReleasePlanFrozen
	if shouldBump {
		f.bumped = true
	}
	f.mu.Unlock()
	if shouldBump {
		// Simulate another process moving the plan from active -> qualifying just before freeze writes.
		cur, err := f.GetReleasePlan(ctx, p.PlanID)
		if err == nil {
			prev := cur.State
			cur.State = hubstore.ReleasePlanQualifying
			_ = f.Store.UpdateReleasePlanIfState(ctx, cur, prev)
		}
	}
	return f.Store.UpdateReleasePlanIfState(ctx, p, expectedState)
}

type failFirstPromoUpsertStore struct {
	hubstore.Store
	mu       sync.Mutex
	failed   bool
	targetID string
	err      error
}

func (f *failFirstPromoUpsertStore) UpsertReleasePromotion(ctx context.Context, p hubstore.ReleasePromotion) (hubstore.ReleasePromotion, error) {
	f.mu.Lock()
	shouldFail := !f.failed && p.PromoID == f.targetID && p.Status == hubstore.ReleasePromoHealthy
	if shouldFail {
		f.failed = true
	}
	f.mu.Unlock()
	if shouldFail {
		return hubstore.ReleasePromotion{}, f.err
	}
	return f.Store.UpsertReleasePromotion(ctx, p)
}
