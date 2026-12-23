package supervisorflows

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubstore"
)

// FakeDefectBeads is an in-memory DefectBeads for tests: filed beads get
// sequential ids and Close marks one closed.
type FakeDefectBeads struct {
	mu     sync.Mutex
	Filed  []DefectBeadSpec
	closed map[string]bool
	// FileErr fails every FileDefectBead.
	FileErr error
}

// FileDefectBead implements DefectBeads.
func (f *FakeDefectBeads) FileDefectBead(_ context.Context, _ DefectsTarget, spec DefectBeadSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FileErr != nil {
		return "", f.FileErr
	}
	f.Filed = append(f.Filed, spec)
	return fmt.Sprintf("fix-%d", len(f.Filed)), nil
}

// DefectBeadClosed implements DefectBeads.
func (f *FakeDefectBeads) DefectBeadClosed(_ context.Context, _ DefectsTarget, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed[id], nil
}

// Close marks bead id closed, as a merged fix does.
func (f *FakeDefectBeads) Close(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed == nil {
		f.closed = map[string]bool{}
	}
	f.closed[id] = true
}

// Specs returns a copy of every filed spec.
func (f *FakeDefectBeads) Specs() []DefectBeadSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Filed)
}

// FakeDefectsRollback is a scripted DefectsRollback that records each call.
type FakeDefectsRollback struct {
	mu      sync.Mutex
	Outcome defects.RollbackOutcome
	Err     error
	Calls   []hubstore.DeploySoak
}

// RollbackSoak implements DefectsRollback.
func (f *FakeDefectsRollback) RollbackSoak(_ context.Context, _ DefectsTarget, soak hubstore.DeploySoak, _ string) (defects.RollbackOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, soak)
	return f.Outcome, f.Err
}

// FakeDefectsReverts is a scripted DefectsRevertSource: it returns Events
// once for any non-empty since and always reports Ref.
type FakeDefectsReverts struct {
	mu     sync.Mutex
	Ref    string
	Events []defects.Event
	Since  []string
}

// RevertEvents implements DefectsRevertSource.
func (f *FakeDefectsReverts) RevertEvents(_ context.Context, _ DefectsTarget, since string) ([]defects.Event, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Since = append(f.Since, since)
	if since == "" {
		return nil, f.Ref, nil
	}
	out := f.Events
	f.Events = nil
	return out, f.Ref, nil
}

// FakeDefectsOrigins is a scripted DefectsOrigins: a query's deploy bead is
// looked up in ByBead, then its commit in BySHA, then release in ByRelease,
// then stack frames in ByFrame, then Head (unless NoHeadFallback); Err fails every call.
type FakeDefectsOrigins struct {
	mu        sync.Mutex
	ByBead    map[string]DeployOrigin
	BySHA     map[string]DeployOrigin
	ByRelease map[string]DeployOrigin
	ByFrame   map[string]DeployOrigin
	Head      DeployOrigin
	Err       error
	Queries   []DeployOriginQuery
}

// DeployOrigin implements DefectsOrigins.
func (f *FakeDefectsOrigins) DeployOrigin(_ context.Context, _ DefectsTarget, q DeployOriginQuery) (DeployOrigin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Queries = append(f.Queries, q)
	if f.Err != nil {
		return DeployOrigin{}, f.Err
	}
	if o, ok := f.ByBead[q.DeployBeadID]; ok && q.DeployBeadID != "" {
		return o, nil
	}
	if o, ok := f.BySHA[q.DeploySHA]; ok && q.DeploySHA != "" {
		return o, nil
	}
	if o, ok := f.ByRelease[q.ReleaseVersion]; ok && q.ReleaseVersion != "" {
		return o, nil
	}
	for _, frame := range q.StackFrames {
		if o, ok := f.ByFrame[frame]; ok {
			return o, nil
		}
		if p := stackFrameFilePath(frame); p != "" {
			if o, ok := f.ByFrame[p]; ok {
				return o, nil
			}
		}
	}
	if q.DeploySHA == "" && !q.NoHeadFallback {
		return f.Head, nil
	}
	return DeployOrigin{}, nil
}
