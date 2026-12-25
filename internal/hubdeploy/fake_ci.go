package hubdeploy

import (
	"context"
	"sync"
	"time"
)

// FakeLocks is an in-memory LockManager for tests (no expiry). For tests
// only; no non-test file names it.
type FakeLocks struct {
	mu   sync.Mutex
	held map[string]LockOwner
}

var _ LockManager = (*FakeLocks)(nil)

// Hold makes owner the holder of key.
func (f *FakeLocks) Hold(key string, owner LockOwner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held == nil {
		f.held = map[string]LockOwner{}
	}
	f.held[key] = owner
}

// Holder returns key's holder, if any.
func (f *FakeLocks) Holder(key string) (LockOwner, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.held[key]
	return o, ok
}

// AcquireLock takes key when it is free or already owner's.
func (f *FakeLocks) AcquireLock(_ context.Context, key string, owner LockOwner, _ time.Duration) (LockOwner, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h, ok := f.held[key]; ok && h != owner {
		return h, false, nil
	}
	if f.held == nil {
		f.held = map[string]LockOwner{}
	}
	f.held[key] = owner
	return owner, true, nil
}

// ReleaseLock drops key when owner holds it.
func (f *FakeLocks) ReleaseLock(_ context.Context, key string, owner LockOwner) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held[key] == owner {
		delete(f.held, key)
	}
	return nil
}

// FakeDispatch is one DispatchWorkflow call.
type FakeDispatch struct {
	Repo, Workflow, Ref string
	Inputs              map[string]string
}

// FakeDispatcher is a recording WorkflowDispatcher for tests. For tests only;
// no non-test file names it.
type FakeDispatcher struct {
	mu    sync.Mutex
	calls []FakeDispatch
}

var _ WorkflowDispatcher = (*FakeDispatcher)(nil)

// DispatchWorkflow records the call.
func (f *FakeDispatcher) DispatchWorkflow(_ context.Context, repo, workflowFile, ref string, inputs map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, FakeDispatch{Repo: repo, Workflow: workflowFile, Ref: ref, Inputs: inputs})
	return nil
}

// Calls is every dispatch, in order.
func (f *FakeDispatcher) Calls() []FakeDispatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeDispatch(nil), f.calls...)
}
