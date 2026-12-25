package hubdeploy

import (
	"context"
	"sync"
)

// FakeLocks is an in-memory LockManager for tests (no expiry). For tests
// only; no non-test file names it.
type FakeLocks struct {
	mu   sync.Mutex
	held map[string]LockRequest
}

var _ LockManager = (*FakeLocks)(nil)

// Hold makes owner the holder of key.
func (f *FakeLocks) Hold(key string, owner LockOwner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held == nil {
		f.held = map[string]LockRequest{}
	}
	f.held[key] = LockRequest{Key: key, Owner: owner}
}

// Holder returns key's holder, if any.
func (f *FakeLocks) Holder(key string) (LockOwner, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.held[key]
	return r.Owner, ok
}

// Lock returns the request key is held under, if any.
func (f *FakeLocks) Lock(key string) (LockRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.held[key]
	return r, ok
}

// AcquireLock takes req.Key when it is free or already req.Owner's.
func (f *FakeLocks) AcquireLock(_ context.Context, req LockRequest) (LockOwner, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h, ok := f.held[req.Key]; ok && h.Owner != req.Owner {
		return h.Owner, false, nil
	}
	if f.held == nil {
		f.held = map[string]LockRequest{}
	}
	f.held[req.Key] = req
	return req.Owner, true, nil
}

// ReleaseLock drops key when owner holds it.
func (f *FakeLocks) ReleaseLock(_ context.Context, key string, owner LockOwner) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.held[key]; ok && r.Owner == owner {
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
	// Err, when set, is every call's error (the call is still recorded).
	Err   error
	mu    sync.Mutex
	calls []FakeDispatch
}

var _ WorkflowDispatcher = (*FakeDispatcher)(nil)

// DispatchWorkflow records the call and returns Err.
func (f *FakeDispatcher) DispatchWorkflow(_ context.Context, repo, workflowFile, ref string, inputs map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, FakeDispatch{Repo: repo, Workflow: workflowFile, Ref: ref, Inputs: inputs})
	return f.Err
}

// Calls is every dispatch, in order.
func (f *FakeDispatcher) Calls() []FakeDispatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeDispatch(nil), f.calls...)
}
