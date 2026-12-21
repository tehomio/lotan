package supervisorflows

import (
	"context"
	"slices"
	"sync"
	"time"
)

// FakeAlertsStateStore is an in-memory AlertsStateStore for tests.
type FakeAlertsStateStore struct {
	mu      sync.Mutex
	Data    map[string][]byte
	LoadErr error
	SaveErr error
	ListErr error
	DelErr  error
}

// LoadSource implements AlertsStateStore.
func (f *FakeAlertsStateStore) LoadSource(_ context.Context, stateKey string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LoadErr != nil {
		return nil, false, f.LoadErr
	}
	raw, ok := f.Data[stateKey]
	if !ok {
		return nil, false, nil
	}
	return slices.Clone(raw), true, nil
}

// SaveSource implements AlertsStateStore.
func (f *FakeAlertsStateStore) SaveSource(_ context.Context, stateKey string, _ int, raw []byte, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.SaveErr != nil {
		return f.SaveErr
	}
	if f.Data == nil {
		f.Data = map[string][]byte{}
	}
	f.Data[stateKey] = slices.Clone(raw)
	return nil
}

// ListSources implements AlertsStateStore.
func (f *FakeAlertsStateStore) ListSources(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	keys := make([]string, 0, len(f.Data))
	for k := range f.Data {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

// DeleteSource implements AlertsStateStore.
func (f *FakeAlertsStateStore) DeleteSource(_ context.Context, stateKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DelErr != nil {
		return f.DelErr
	}
	delete(f.Data, stateKey)
	return nil
}

// FakeRenovateStateStore is an in-memory RenovateStateStore for tests.
type FakeRenovateStateStore struct {
	mu      sync.Mutex
	Data    []byte
	LoadErr error
	SaveErr error
	Saves   int
}

// Load implements RenovateStateStore.
func (f *FakeRenovateStateStore) Load(_ context.Context) ([]byte, bool, error) {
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

// Save implements RenovateStateStore.
func (f *FakeRenovateStateStore) Save(_ context.Context, _ int, raw []byte, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.SaveErr != nil {
		return f.SaveErr
	}
	f.Data = slices.Clone(raw)
	f.Saves++
	return nil
}
