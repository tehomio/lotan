package supervisorflows

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/telemetry"
)

var (
	_ DevOpsSource        = (*FakeDevOpsSource)(nil)
	_ DevOpsFactorySource = (*FakeDevOpsFactory)(nil)
	_ DevOpsBeads         = (*FakeDevOpsBeads)(nil)
	_ DevOpsMetrics       = (*FakeDevOpsMetrics)(nil)
	_ DevOpsStateStore    = (*FakeDevOpsStateStore)(nil)
)

// FakeDevOpsSource is a scripted DevOpsSource: each Collect returns the next
// batch (an empty collection once they run out), or Err when set.
type FakeDevOpsSource struct {
	mu      sync.Mutex
	Batches []DevOpsCollection
	Err     error
	Calls   int
}

// Collect implements DevOpsSource.
func (f *FakeDevOpsSource) Collect(context.Context, DevOpsTarget, time.Time) (DevOpsCollection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.Err != nil {
		return DevOpsCollection{}, f.Err
	}
	if len(f.Batches) == 0 {
		return DevOpsCollection{}, nil
	}
	b := f.Batches[0]
	f.Batches = f.Batches[1:]
	return b, nil
}

// FakeDevOpsFactory is a DevOpsFactorySource answering Velocity.
type FakeDevOpsFactory struct {
	Summary DevOpsFactoryVelocity
	Err     error
}

// Velocity implements DevOpsFactorySource.
func (f *FakeDevOpsFactory) Velocity(context.Context, DevOpsTarget, time.Time) (DevOpsFactoryVelocity, error) {
	return f.Summary, f.Err
}

// FakeDevOpsBeads is a DevOpsBeads reporting Open velocity beads.
type FakeDevOpsBeads struct {
	Open int
	Err  error
}

// OpenVelocityBeads implements DevOpsBeads.
func (f *FakeDevOpsBeads) OpenVelocityBeads(context.Context, DevOpsTarget) (int, error) {
	return f.Open, f.Err
}

// FakeDevOpsMetrics records every observation it is handed.
type FakeDevOpsMetrics struct {
	mu        sync.Mutex
	Events    []telemetry.DevOpsEvent
	Snapshots []telemetry.DevOpsSnapshot
}

// RecordEvent implements DevOpsMetrics.
func (f *FakeDevOpsMetrics) RecordEvent(_ context.Context, ev telemetry.DevOpsEvent) {
	f.mu.Lock()
	f.Events = append(f.Events, ev)
	f.mu.Unlock()
}

// RecordSnapshot implements DevOpsMetrics.
func (f *FakeDevOpsMetrics) RecordSnapshot(_ context.Context, snap telemetry.DevOpsSnapshot) {
	f.mu.Lock()
	f.Snapshots = append(f.Snapshots, snap)
	f.mu.Unlock()
}

// FakeDevOpsStateStore is an in-memory DevOpsStateStore for tests.
type FakeDevOpsStateStore struct {
	mu      sync.Mutex
	Data    []byte
	LoadErr error
	SaveErr error
	Saves   int
}

// Load implements DevOpsStateStore.
func (f *FakeDevOpsStateStore) Load(context.Context) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LoadErr != nil {
		return nil, false, f.LoadErr
	}
	if len(f.Data) == 0 {
		return nil, false, nil
	}
	return slices.Clone(f.Data), true, nil
}

// Save implements DevOpsStateStore.
func (f *FakeDevOpsStateStore) Save(_ context.Context, _ int, raw []byte, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.SaveErr != nil {
		return f.SaveErr
	}
	f.Data = slices.Clone(raw)
	f.Saves++
	return nil
}
