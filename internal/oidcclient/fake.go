package oidcclient

import (
	"context"
	"sync"
)

var _ TokenProvider = (*FakeTokenProvider)(nil)

// FakeTokenProvider is the in-memory double for TokenProvider. It is a
// non-test file (fake.go) so other packages' tests can import it; only
// _test.go files should reference it.
//
// Token returns Current. ForceRefresh advances to the next entry of Refreshed
// (the last one repeats) and records the rejected token. Err, when set, is
// returned by both methods.
type FakeTokenProvider struct {
	mu sync.Mutex
	// Current is the token Token returns until a ForceRefresh replaces it.
	Current string
	// Refreshed are the tokens successive ForceRefresh calls return.
	Refreshed []string
	// Err is returned by Token and ForceRefresh when non-nil.
	Err error

	tokenCalls int
	rejected   []string
}

// Token returns the current token.
func (f *FakeTokenProvider) Token(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCalls++
	if f.Err != nil {
		return "", f.Err
	}
	return f.Current, nil
}

// ForceRefresh records rejectedToken and switches to the next refreshed token.
func (f *FakeTokenProvider) ForceRefresh(_ context.Context, rejectedToken string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejected = append(f.rejected, rejectedToken)
	if f.Err != nil {
		return "", f.Err
	}
	if len(f.Refreshed) > 0 {
		f.Current = f.Refreshed[0]
		if len(f.Refreshed) > 1 {
			f.Refreshed = f.Refreshed[1:]
		}
	}
	return f.Current, nil
}

// TokenCalls reports how many times Token was called.
func (f *FakeTokenProvider) TokenCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenCalls
}

// Rejected returns the rejected tokens passed to ForceRefresh, in order.
func (f *FakeTokenProvider) Rejected() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.rejected...)
}
