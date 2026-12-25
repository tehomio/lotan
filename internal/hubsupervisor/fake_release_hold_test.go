package hubsupervisor_test

import (
	"context"
	"errors"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// runNamingFails is a store on which every write that names a run in
// hold_run_id fails, as when the hub stops before it names the run. Writes
// that name no run pass through, so a hold stored apart from its run
// (one write for the hold, a second for the run) stays behind.
type runNamingFails struct {
	hubstore.Store
}

var errNamingRun = errors.New("the hub stopped before it named the run")

func (s runNamingFails) UpsertReleaseTrainRunHold(ctx context.Context, rt hubstore.ReleaseTrain, runID string) error {
	if runID != "" {
		return errNamingRun
	}
	return s.Store.UpsertReleaseTrainRunHold(ctx, rt, runID)
}

func (s runNamingFails) UpsertReleaseTrainRunHoldIfUpdatedAt(ctx context.Context, rt hubstore.ReleaseTrain, runID string, expectedUpdatedAt time.Time) error {
	if runID != "" {
		return errNamingRun
	}
	return s.Store.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, rt, runID, expectedUpdatedAt)
}

func (s runNamingFails) SetReleaseTrainHoldRunID(ctx context.Context, hubRepoID, runID string) error {
	if runID != "" {
		return errNamingRun
	}
	return s.Store.SetReleaseTrainHoldRunID(ctx, hubRepoID, runID)
}
